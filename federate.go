package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Federated overview (#279): one roster across machines. Every hopper serves
// its own board as JSON at /api/roster (read-only, Host allowlist only); an
// aggregator (serve --peers) pulls those boards, merges them into one roster and
// renders /overview. The overview proxies no action: it fetches only
// GET /api/roster and emits no write markup, so the read-only guarantee is
// structural, not a guard that can be missed.

// federateBodyCap bounds a peer's /api/roster response. A roster of live agents
// is small; a few MiB is far more than any real board and caps a hostile or
// broken peer.
const federateBodyCap = 4 << 20

// overviewDefaultRefresh is the overview's poll cadence in seconds, independent
// of CLODHOPPER_REFRESH_SECS (the local board's default). The UI dropdown
// (?refresh=N) overrides it per view.
const overviewDefaultRefresh = 60

// rosterWire is one hopper's /api/roster payload: its hostname and its live
// board as wireRows. The struct lives only at the boundary; the aggregator
// decodes each row back into an Agent. Version skew rides on encoding/json's
// defaults — unknown fields ignored, missing ones zero — so there is no version
// field: a field may be added later, but an existing field's meaning must not
// change.
type rosterWire struct {
	Host string    `json:"host"`
	Rows []wireRow `json:"rows"`
}

// wireRow is the curated field set the overview displays, with explicit JSON
// tags. It carries no Cwd, pane id, memory, block-picker option or PR link:
// less than / shows a non-exec viewer. Durations travel as seconds-ago so clock
// skew between machines cannot distort them; the aggregator rebases them on its
// own now.
type wireRow struct {
	SessionID   string `json:"session_id"`
	SourceApp   string `json:"source_app"`
	Branch      string `json:"branch"`
	BranchGuess string `json:"branch_guess"`
	Rebasing    bool   `json:"rebasing"`
	Worktree    string `json:"worktree"`
	TmuxSession string `json:"tmux_session"`
	ClaudeName  string `json:"claude_name"`

	Status          string `json:"status"`
	StatusRank      int    `json:"status_rank"`
	Doing           string `json:"doing"`
	DoingActive     bool   `json:"doing_active"`
	IdleSecs        int    `json:"idle_secs"`
	WaitingOn       string `json:"waiting_on"`
	WaitingOnDetail string `json:"waiting_on_detail"`
	SubagentSecs    int    `json:"subagent_secs"`

	Model    string `json:"model"`    // the aggregator derives label and tier with modelLabel
	Launcher string `json:"launcher"` // "nono", "claude" or ""; toAgent drops any other value

	CI            string `json:"ci"`
	CIFails       int    `json:"ci_fails"`
	CIPasses      int    `json:"ci_passes"`
	CIConflict    bool   `json:"ci_conflict"`
	CIDraft       bool   `json:"ci_draft"`
	CIDone        string `json:"ci_done"`
	CIQueue       string `json:"ci_queue"`
	CIQueuePos    int    `json:"ci_queue_pos"`
	CIQueueStuck  bool   `json:"ci_queue_stuck"`
	CIQueueReason string `json:"ci_queue_reason"`

	BlockedOn string `json:"blocked_on"` // the label only; a pane block is the fixed "a tmux pane"
}

// toWireRow projects an Agent onto the wire for /api/roster. now rebases the
// subagent age to seconds-ago.
func toWireRow(a Agent, now time.Time) wireRow {
	w := wireRow{
		SessionID: a.SessionID, SourceApp: a.SourceApp, Branch: a.Branch,
		BranchGuess: a.BranchGuess, Rebasing: a.Rebasing, Worktree: a.Worktree,
		TmuxSession: a.TmuxSession, ClaudeName: a.ClaudeName,
		Status: a.Status, StatusRank: a.StatusRank, Doing: a.Doing, DoingActive: a.DoingActive,
		IdleSecs: a.IdleSecs, WaitingOn: a.WaitingOn, WaitingOnDetail: a.WaitingOnDetail,
		Model: a.Model, Launcher: a.Launcher,
		CI: a.CI, CIFails: a.CIFails, CIPasses: a.CIPasses, CIConflict: a.CIConflict,
		CIDraft: a.CIDraft, CIDone: a.CIDone, CIQueue: a.CIQueue, CIQueuePos: a.CIQueuePos,
		CIQueueStuck: a.CIQueueStuck, CIQueueReason: a.CIQueueReason,
		BlockedOn: a.BlockedOn,
	}
	if a.SubagentSince != 0 {
		w.SubagentSecs = int(max(0, now.Unix()-a.SubagentSince))
	}
	// "pane %N" means nothing on another machine, so a pane block gets fixed text.
	if a.BlockedOnPane != "" {
		w.BlockedOn = "a tmux pane"
	}
	return w
}

// toAgent decodes a wireRow back into an Agent tagged with its machine. entry is
// the machine's key (the configured peer entry) and label its display name; now
// rebases the seconds-ago durations onto the aggregator's clock. The model label
// and tier are derived locally so a peer string never becomes a CSS class.
func (wr wireRow) toAgent(entry, label string, now time.Time) Agent {
	a := Agent{
		SessionID: wr.SessionID, SourceApp: wr.SourceApp, Branch: wr.Branch,
		BranchGuess: wr.BranchGuess, Rebasing: wr.Rebasing, Worktree: wr.Worktree,
		TmuxSession: wr.TmuxSession, ClaudeName: wr.ClaudeName,
		Status: wr.Status, StatusRank: wr.StatusRank, Doing: wr.Doing, DoingActive: wr.DoingActive,
		WaitingOn: wr.WaitingOn, WaitingOnDetail: wr.WaitingOnDetail,
		Model: wr.Model,
		CI:    wr.CI, CIFails: wr.CIFails, CIPasses: wr.CIPasses, CIConflict: wr.CIConflict,
		CIDraft: wr.CIDraft, CIDone: wr.CIDone, CIQueue: wr.CIQueue, CIQueuePos: wr.CIQueuePos,
		CIQueueStuck: wr.CIQueueStuck, CIQueueReason: wr.CIQueueReason,
		BlockedOn:    wr.BlockedOn,
		Machine:      entry,
		MachineLabel: label,
		MachineLink:  "http://" + entry + "/",
	}
	a.ModelLabel, a.ModelTier = modelLabel(a.Model)
	// Only the two known launchers survive, so a peer string never reaches the page as one.
	if wr.Launcher == "nono" || wr.Launcher == "claude" {
		a.Launcher = wr.Launcher
	}
	a.IdleSecs = wr.IdleSecs
	a.Idle = humanizeSeconds(wr.IdleSecs)
	a.IdleSince = now.Unix() - int64(wr.IdleSecs)
	if wr.SubagentSecs > 0 {
		a.SubagentSince = now.Unix() - int64(wr.SubagentSecs)
		a.SubagentAge = humanizeSeconds(wr.SubagentSecs)
	}
	return a
}

// handleRoster serves this machine's board as JSON for an aggregator. It builds
// rows the way / does for a peer that FAILS the exec gate (buildRoster with
// execOK false), whoever is asking and whatever --enable-merge says: no
// block-picker lookups, no foreground-command text. peekRepos is false too: the
// wire carries no Repo, so the git remote lookup would be wasted. Host allowlist
// only (via newServeMux); no CSRF token, no peer gate.
func handleRoster(w http.ResponseWriter, _ *http.Request, db *sql.DB, ci *cwdCache[ciResult], peek *peekConfig, act *actionConfig) {
	now := time.Now()
	waitCap := time.Duration(waitingRetainHours()) * time.Hour
	rb, err := buildRoster(db, ci, peek, act, false, false, waitCap, now)
	if err != nil {
		http.Error(w, "roster error", http.StatusInternalServerError)
		return
	}
	wire := rosterWire{Host: dashboardTitle(), Rows: make([]wireRow, 0, len(rb.agents))}
	for _, a := range rb.agents {
		wire.Rows = append(wire.Rows, toWireRow(a, now))
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(wire)
}

// peerNotice names a machine whose rows are missing from the overview. For a
// peer (Local false) that is an unreachable one: the configured entry, the
// reason (built from the status code or a coarse transport/decode error class,
// never the peer's body) and how long ago it last answered ("never" before its
// first success). For the local machine (Local true) it is a failed local
// roster build: Entry is this hostname, Reason says so, and LastSeen is unused.
type peerNotice struct {
	Entry    string
	Reason   string
	LastSeen string
	Local    bool // this machine's own roster failed to build, not an unreachable peer
}

// peerMemo is the aggregator's per-peer memory of its last successful fetch.
type peerMemo struct {
	at    time.Time
	label string
}

// machineOption is one entry of the overview's machine dropdown, which lists
// every configured machine whether or not it answered this render.
type machineOption struct {
	Key   string `json:"value"` // the filter key (?machine=<key>): a peer entry, or the local hostname
	Label string `json:"label"` // display label: the peer's last reported host, else its entry
}

// overviewData is everything the overview render needs: the merged roster plus
// the chrome the shell and poll response fill in.
type overviewData struct {
	Rows           []Agent         // merged, sorted, grouped and filtered
	Notices        []peerNotice    // unreachable peers this render
	Machines       []machineOption // every configured machine, for the dropdown
	Sources        []string        // source_app option list, from the merged rows
	Branches       []string        // branch option list
	AgentCount     int             // rows shown after filtering
	MachineCount   int             // machines that contributed to this view: local (if it built) plus peers that answered
	FilterMachine  string
	FilterSource   string
	FilterBranch   string
	RefreshSecs    int
	RefreshOptions []refreshOption
	Signature      string
	Host           string // dashboardTitle(), for the browser-tab <title>
	Loading        bool   // the pre-poll shell: show a loading line, not the "no agents" empty state

	// Debug, PeekEnabled and ExecEnabled only exist so the shared "styles" define
	// (which the dashboard gates a couple of table min-width rules on) renders for
	// the overview too. They are always false: the overview has no such columns and
	// no write path.
	Debug       bool
	PeekEnabled bool
	ExecEnabled bool
}

// aggregator is the serve --peers state: the configured peers, this machine's
// hostname (so a peer reporting it is skipped), a dedicated fan-out client, a
// closure that builds the local rows the same way /api/roster would, and the
// per-peer last-success memory. One instance is the expected use, so nothing is
// memoised between polls beyond that last-success time.
type aggregator struct {
	peers        []string
	self         string
	bindHost     string
	allowedHosts []string
	client       *http.Client
	localRows    func(now time.Time) ([]Agent, error)

	mu       sync.Mutex
	lastSeen map[string]peerMemo
	selfSeen map[string]bool // peer entries that have reported our own hostname; dropped from the dropdown and count
}

// newFederateClient is the overview's dedicated client: 2s to connect so a
// sleeping machine fails fast, 15s overall so a busy healthy peer (8-12s cold)
// still answers, no proxy from the environment, and redirects not followed.
func newFederateClient() *http.Client {
	return &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			Proxy:       nil,
			DialContext: (&net.Dialer{Timeout: 2 * time.Second}).DialContext,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func newAggregator(peers []string, bindHost string, allowed []string, client *http.Client, localRows func(now time.Time) ([]Agent, error)) *aggregator {
	return &aggregator{
		peers: peers, self: dashboardTitle(), bindHost: bindHost, allowedHosts: allowed,
		client: client, localRows: localRows,
		lastSeen: map[string]peerMemo{}, selfSeen: map[string]bool{},
	}
}

// peerResult is one peer's fan-out outcome: rows on success, a notice on
// failure, and self=true (rows and notice both nil) when the peer reported our
// own hostname (skipped everywhere, dropdown and count included).
type peerResult struct {
	rows   []Agent
	notice *peerNotice
	self   bool
}

// fetch pulls one peer's /api/roster. A non-200, undecodable JSON or any
// transport error yields a notice; a peer reporting our own hostname yields
// self=true (silently skipped). The caller's context cancels the request, so a
// closed overview tab tears the fan-out down.
func (ag *aggregator) fetch(ctx context.Context, entry string, now time.Time) peerResult {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+entry+"/api/roster", nil)
	if err != nil {
		return peerResult{notice: ag.notice(entry, "bad peer address", now)}
	}
	resp, err := ag.client.Do(req)
	if err != nil {
		return peerResult{notice: ag.notice(entry, "no answer", now)}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return peerResult{notice: ag.notice(entry, httpReason(resp.StatusCode), now)}
	}
	var wire rosterWire
	if err := json.NewDecoder(io.LimitReader(resp.Body, federateBodyCap)).Decode(&wire); err != nil {
		return peerResult{notice: ag.notice(entry, "unreadable response", now)}
	}
	// A peer reporting our own hostname (one shared CLODHOPPER_PEERS on every
	// machine) would double the local rows, so skip it silently — and remember it
	// so machines() drops it from the dropdown and the "across N machines" count.
	if wire.Host != "" && strings.EqualFold(wire.Host, ag.self) {
		ag.mu.Lock()
		ag.selfSeen[entry] = true
		ag.mu.Unlock()
		return peerResult{self: true}
	}
	label := wire.Host
	if label == "" {
		label = entry
	}
	ag.remember(entry, label, now)
	rows := make([]Agent, 0, len(wire.Rows))
	for _, wr := range wire.Rows {
		rows = append(rows, wr.toAgent(entry, label, now))
	}
	return peerResult{rows: rows}
}

// httpReason turns a peer's status code into an operator-actionable reason. The
// two it can fix (a Host it has not allowlisted, a version too old to serve
// /api/roster) get their own line; anything else is reported as the bare code.
func httpReason(code int) string {
	switch code {
	case http.StatusMisdirectedRequest: // 421: the peer did not recognise the Host we sent
		return "HTTP 421, add this name to its CLODHOPPER_ALLOWED_HOSTS"
	case http.StatusNotFound: // 404: a peer too old to serve /api/roster
		return "HTTP 404, needs upgrading"
	}
	return "HTTP " + strconv.Itoa(code)
}

// notice builds a failure notice for entry, reading its last-success time.
func (ag *aggregator) notice(entry, reason string, now time.Time) *peerNotice {
	ag.mu.Lock()
	memo, ok := ag.lastSeen[entry]
	ag.mu.Unlock()
	last := "never"
	if ok {
		last = humanizeSeconds(int(max(0, now.Unix()-memo.at.Unix()))) + " ago"
	}
	return &peerNotice{Entry: entry, Reason: reason, LastSeen: last}
}

// remember records a peer's successful fetch time and label. A peer that once
// reported our own hostname but now reports its own is no longer self, so its
// selfSeen flag is cleared under the same lock — else it would stay hidden from
// the dropdown and count until a restart.
func (ag *aggregator) remember(entry, label string, now time.Time) {
	ag.mu.Lock()
	ag.lastSeen[entry] = peerMemo{at: now, label: label}
	delete(ag.selfSeen, entry)
	ag.mu.Unlock()
}

// selfReported reports whether entry is a peer currently hidden as a self-report
// (it answered with this machine's own hostname on its last successful fetch).
func (ag *aggregator) selfReported(entry string) bool {
	ag.mu.Lock()
	defer ag.mu.Unlock()
	return ag.selfSeen[entry]
}

// effectiveMachine canonicalises a ?machine= value against the current valid
// filter keys (those machines() returns), so the exact compare in filterOverview
// and the <select> both match. A peer entry currently hidden as a self-report
// maps to the local hostname; otherwise a value matching a key case-insensitively
// returns that key's exact spelling, and one matching no key returns "" (no
// filter, so the dropdown's "all" really shows every row rather than blanking the
// board). Both overview() and shell() route the filter through it, so the shell
// and the first poll agree. selfReported() and machines() each take ag.mu (called
// only here, outside the lock).
func (ag *aggregator) effectiveMachine(machine string) string {
	if machine == "" {
		return ""
	}
	if ag.selfReported(machine) {
		return ag.self
	}
	fold := ""
	for _, m := range ag.machines() {
		if machine == m.Key {
			return m.Key
		}
		if fold == "" && strings.EqualFold(machine, m.Key) {
			fold = m.Key
		}
	}
	return fold
}

// machines lists the machines for the dropdown: the local machine first, then
// each configured peer entry labelled with its last reported host. A peer that
// has reported our own hostname (selfSeen), or whose entry is literally the
// local hostname, is dropped: it is this machine, so it must not add a second
// option under a key that already belongs to the local machine.
func (ag *aggregator) machines() []machineOption {
	out := make([]machineOption, 0, len(ag.peers)+1)
	out = append(out, machineOption{Key: ag.self, Label: ag.self})
	ag.mu.Lock()
	defer ag.mu.Unlock()
	for _, e := range ag.peers {
		if ag.selfSeen[e] || strings.EqualFold(e, ag.self) {
			continue
		}
		label := e
		if memo, ok := ag.lastSeen[e]; ok && memo.label != "" {
			label = memo.label
		}
		out = append(out, machineOption{Key: e, Label: label})
	}
	return out
}

// localNotice reports that this machine's own roster could not be built, in the
// same notice list the peers use. Local is set so the template drops the
// "unreachable … last seen" phrasing, which reads wrong for the local machine.
func (ag *aggregator) localNotice() *peerNotice {
	return &peerNotice{Entry: ag.self, Reason: "local roster could not be built", Local: true}
}

// overview builds the merged roster: it fans out to every peer in parallel,
// builds its own local rows the same way, merges and shares the roster sort and
// grouping, then filters by machine, source and branch. A peer that fails
// contributes no rows and a notice instead; a failed local build is likewise a
// notice, not a silently missing machine. The page never blocks on a peer. ctx
// is the caller's: a closed tab cancels the fan-out. Local rows take the same
// wire round-trip the peers do (toWireRow → toAgent), so every row renders from
// the identical, non-exec field set — no Cwd copy button, no block-jump button,
// nothing the overview has no handler for — differing only in machine and link.
func (ag *aggregator) overview(ctx context.Context, machine, source, branch string, refresh int, now time.Time) overviewData {
	results := make([]peerResult, len(ag.peers))
	var wg sync.WaitGroup
	for i, e := range ag.peers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = ag.fetch(ctx, e, now)
		}()
	}

	var rows []Agent
	var notices []peerNotice
	machineCount := 0 // machines that contributed to this view, for "across N machines"
	if local, err := ag.localRows(now); err != nil {
		notices = append(notices, *ag.localNotice())
	} else {
		machineCount++
		for _, a := range local {
			ra := toWireRow(a, now).toAgent(ag.self, ag.self, now)
			ra.MachineLink = "/" // the local row links to this machine's own board, not http://self/
			rows = append(rows, ra)
		}
	}
	wg.Wait()

	for _, res := range results {
		if res.self {
			continue // this machine reported through a peer entry; already counted as local
		}
		if res.notice != nil {
			notices = append(notices, *res.notice)
			continue
		}
		machineCount++
		rows = append(rows, res.rows...)
	}

	sortRoster(rows)
	markGroups(rows)

	machine = ag.effectiveMachine(machine)

	sources := overviewSources(rows, source)
	branches := rosterBranches(rows, branch)
	rows = filterOverview(rows, machine, source, branch)

	d := overviewData{
		Rows: rows, Notices: notices, Machines: ag.machines(),
		Sources: sources, Branches: branches,
		AgentCount: len(rows), MachineCount: machineCount,
		FilterMachine: machine, FilterSource: source, FilterBranch: branch,
		RefreshSecs: refresh, RefreshOptions: refreshOptions(refresh),
		Host: ag.self,
	}
	d.Signature = overviewSignature(d)
	return d
}

// shell builds the overview's page-shell data WITHOUT fanning out to peers: only
// the chrome the shell renders (the machine dropdown from config, the filters and
// the refresh select). The first poll fills in the rows, so a sleeping machine
// never delays the shell. Rows, Notices and Signature stay zero here, and
// Loading is set so the pre-poll shell shows a loading line, not the "no agents"
// empty state, which belongs only to a real answer. MachineCount is the
// configured machines as a pre-poll estimate; the first poll replaces it.
func (ag *aggregator) shell(machine, source, branch string, refresh int) overviewData {
	machine = ag.effectiveMachine(machine)
	machines := ag.machines()
	return overviewData{
		Loading:  true,
		Machines: machines, MachineCount: len(machines),
		FilterMachine: machine, FilterSource: source, FilterBranch: branch,
		RefreshSecs: refresh, RefreshOptions: refreshOptions(refresh),
		Host: ag.self,
	}
}

// filterOverview narrows the merged rows to a machine, source_app and branch
// ("" matches any), the way filterRows does for the local board, re-marking
// groups so a dropped first group leaves no leading divider.
func filterOverview(rows []Agent, machine, source, branch string) []Agent {
	if machine == "" && source == "" && branch == "" {
		return rows
	}
	out := slices.DeleteFunc(slices.Clone(rows), func(a Agent) bool {
		return (machine != "" && a.Machine != machine) ||
			(source != "" && a.SourceApp != source) ||
			(branch != "" && a.Branch != branch)
	})
	markGroups(out)
	return out
}

// overviewSources is the distinct source_app values across the merged rows (plus
// the current selection, so a filtered-away app stays selectable), sorted.
func overviewSources(rows []Agent, selected string) []string {
	seen := map[string]bool{}
	var out []string
	for _, a := range rows {
		if a.SourceApp != "" && !seen[a.SourceApp] {
			seen[a.SourceApp] = true
			out = append(out, a.SourceApp)
		}
	}
	if selected != "" && !seen[selected] {
		out = append(out, selected)
	}
	slices.Sort(out)
	return out
}

// overviewSignature fingerprints the report-worthy view so the poller swaps only
// on a real change. The hashed fields are exactly those the overview row
// template ("overviewcontent") and the shared defines it calls
// (branchcelloverview, statuscell, blockchip, cicell, modelchip) read — so any
// rendered change repaints and nothing cosmetic does. Like viewSignature it uses
// %q for free text, so one field's tail cannot masquerade as the next field's
// head (a collision there is a stale board). It omits purely time-derived values
// — the idle counter and its IdleSince anchor, the subagent age and its
// SubagentSince anchor (both rebased onto the aggregator's clock every poll, so
// they would jitter), and a notice's last-seen clock. A started/stopped subagent
// still repaints: its Status and WaitingOn count are hashed.
//
// ModelLabel/ModelTier are derived from Model (modelLabel), so hashing Model
// covers the model chip; GroupKey/GroupStart/Grouped cover the grouping accents
// and dividers rowClass emits. NestDepth and BlockedAlso are deliberately NOT
// hashed: nestBlocked never runs on the overview (so NestDepth stays 0 and no
// nestmark is rendered) and the wire carries no BlockedAlso, so neither can ever
// be set on an overview row — hashing them would only pretend the overview nests.
func overviewSignature(d overviewData) string {
	h := fnv.New64a()
	fmt.Fprintf(h, "a:%d|m:%d", d.AgentCount, d.MachineCount)
	for _, a := range d.Rows {
		fmt.Fprintf(h, "|r:%q:%q:%q:%q:%d:%t:%t:%q:%q:%q:%q:%t:%q:%q:%q:%q:%q:%q:%q:%t:%q:%d:%d:%t:%t:%q:%q:%d:%t:%q:%q",
			a.Machine, a.MachineLabel, a.MachineLink, a.SessionID, a.StatusRank, a.GroupStart, a.Grouped, a.GroupKey,
			a.SourceApp, a.Branch, a.Worktree, a.Rebasing, a.BranchGuess, a.TmuxSession, a.ClaudeName,
			a.Status, a.WaitingOn, a.WaitingOnDetail, a.Doing, a.DoingActive, a.Model,
			a.CIFails, a.CIPasses, a.CIConflict, a.CIDraft, a.CIDone, a.CIQueue, a.CIQueuePos, a.CIQueueStuck, a.CIQueueReason,
			a.CI)
		fmt.Fprintf(h, ":%q:%q", a.BlockedOn, a.Launcher)
	}
	for _, n := range d.Notices {
		fmt.Fprintf(h, "|u:%q:%q:%t", n.Entry, n.Reason, n.Local)
	}
	return strconv.FormatUint(h.Sum64(), 16)
}

// renderOverviewRoster is the overview's swapped region (the heading, notices and
// merged roster table), returned by the poll endpoint. It renders the shared
// template set's "overviewcontent" define, reusing the dashboard's chip partials;
// no peer string becomes a CSS class (ciClass/rowClass map to closed sets and the
// model tier is derived locally). A render error is surfaced to the caller, not
// swallowed as an empty roster that would blank the poller's table.
func renderOverviewRoster(d overviewData) (string, error) {
	var buf bytes.Buffer
	if err := dashboardTmpl.ExecuteTemplate(&buf, "overviewcontent", d); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// overviewRefresh reads the ?refresh=N poll cadence (seconds), falling back to the
// overview default; a value out of range is ignored, not clamped.
func overviewRefresh(q url.Values) int {
	if v := q.Get("refresh"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 && n <= refreshMax {
			return n
		}
	}
	return overviewDefaultRefresh
}

// handleOverview serves the overview page shell. It does NOT fan out to peers
// (ag.shell): the shell renders at once and the first poll fills the roster, so a
// sleeping machine costs only that first poll. Gated like the actions
// (execPeerAllowed): loopback or Tailscale only, so peers' rows never leave the
// tailnet.
func handleOverview(w http.ResponseWriter, r *http.Request, ag *aggregator) {
	if ok, why := execPeerAllowed(r, ag.bindHost, ag.allowedHosts, true); !ok {
		http.Error(w, why, http.StatusForbidden)
		return
	}
	q := r.URL.Query()
	d := ag.shell(q.Get("machine"), q.Get("source_app"), q.Get("branch"), overviewRefresh(q))
	var buf bytes.Buffer
	if err := dashboardTmpl.ExecuteTemplate(&buf, "overview", d); err != nil {
		http.Error(w, "render error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = buf.WriteTo(w)
}

// handleOverviewState is the overview's poll endpoint: it fans out to peers and
// returns the merged roster HTML plus the option lists the page fills its selects
// from. Same gate as handleOverview.
func handleOverviewState(w http.ResponseWriter, r *http.Request, ag *aggregator) {
	if ok, why := execPeerAllowed(r, ag.bindHost, ag.allowedHosts, true); !ok {
		http.Error(w, why, http.StatusForbidden)
		return
	}
	q := r.URL.Query()
	data := ag.overview(r.Context(), q.Get("machine"), q.Get("source_app"), q.Get("branch"), overviewRefresh(q), time.Now())
	html, err := renderOverviewRoster(data)
	if err != nil {
		http.Error(w, "render error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"signature": data.Signature,
		"html":      html,
		"sources":   data.Sources,
		"branches":  data.Branches,
		"machines":  data.Machines,      // so the poller can refill the machine select (a self entry only becomes known on the first poll)
		"machine":   data.FilterMachine, // the effective filter (self-remapped), so the select agrees with the rows
	})
}
