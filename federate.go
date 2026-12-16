package main

import (
	"bytes"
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

	Model string `json:"model"` // the aggregator derives label and tier with modelLabel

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
		Model: a.Model,
		CI:    a.CI, CIFails: a.CIFails, CIPasses: a.CIPasses, CIConflict: a.CIConflict,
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
// block-picker lookups, no foreground-command text. Host allowlist only (via
// newServeMux); no CSRF token, no peer gate.
func handleRoster(w http.ResponseWriter, _ *http.Request, db *sql.DB, ci *cwdCache[ciResult], peek *peekConfig, act *actionConfig) {
	now := time.Now()
	waitCap := time.Duration(waitingRetainHours()) * time.Hour
	rb, err := buildRoster(db, ci, peek, act, false, waitCap, now)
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

// peerNotice names an unreachable peer in the overview: the configured entry,
// the reason (built from the status code or error class, never the peer's body)
// and how long ago it last answered ("never" before its first success).
type peerNotice struct {
	Entry    string
	Reason   string
	LastSeen string
}

// peerMemo is the aggregator's per-peer memory of its last successful fetch.
type peerMemo struct {
	at    time.Time
	label string
}

// machineOption is one entry of the overview's machine dropdown, which lists
// every configured machine whether or not it answered this render.
type machineOption struct {
	Key   string // the filter key (?machine=<key>): a peer entry, or the local hostname
	Label string // display label: the peer's last reported host, else its entry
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
	MachineCount   int             // machines in the federation (len(Machines))
	FilterMachine  string
	FilterSource   string
	FilterBranch   string
	RefreshSecs    int
	RefreshOptions []refreshOption
	Signature      string
	Host           string    // dashboardTitle(), for the browser-tab <title>
	Now            time.Time // render time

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
		client: client, localRows: localRows, lastSeen: map[string]peerMemo{},
	}
}

// peerResult is one peer's fan-out outcome: rows on success, a notice on
// failure, and both nil when the peer reported our own hostname (skipped).
type peerResult struct {
	rows   []Agent
	notice *peerNotice
}

// fetch pulls one peer's /api/roster. A non-200, undecodable JSON or any
// transport error yields a notice; a peer reporting our own hostname yields
// neither (silently skipped).
func (ag *aggregator) fetch(entry string, now time.Time) peerResult {
	req, err := http.NewRequest(http.MethodGet, "http://"+entry+"/api/roster", nil)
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
	// machine) would double the local rows, so skip it silently.
	if wire.Host != "" && strings.EqualFold(wire.Host, ag.self) {
		return peerResult{}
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

// remember records a peer's successful fetch time and label.
func (ag *aggregator) remember(entry, label string, now time.Time) {
	ag.mu.Lock()
	ag.lastSeen[entry] = peerMemo{at: now, label: label}
	ag.mu.Unlock()
}

// machines lists every configured machine for the dropdown: the local machine
// first, then each peer entry labelled with its last reported host.
func (ag *aggregator) machines() []machineOption {
	out := make([]machineOption, 0, len(ag.peers)+1)
	out = append(out, machineOption{Key: ag.self, Label: ag.self})
	ag.mu.Lock()
	defer ag.mu.Unlock()
	for _, e := range ag.peers {
		label := e
		if memo, ok := ag.lastSeen[e]; ok && memo.label != "" {
			label = memo.label
		}
		out = append(out, machineOption{Key: e, Label: label})
	}
	return out
}

// overview builds the merged roster: it fans out to every peer in parallel,
// builds its own local rows the same way, merges and shares the roster sort and
// grouping, then filters by machine, source and branch. A peer that fails
// contributes no rows and a notice instead; the page never blocks on it.
func (ag *aggregator) overview(machine, source, branch string, refresh int, now time.Time) overviewData {
	results := make([]peerResult, len(ag.peers))
	var wg sync.WaitGroup
	for i, e := range ag.peers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = ag.fetch(e, now)
		}()
	}

	var rows []Agent
	if local, err := ag.localRows(now); err == nil {
		for i := range local {
			local[i].Machine, local[i].MachineLabel, local[i].MachineLink = ag.self, ag.self, "/"
		}
		rows = local
	}
	wg.Wait()

	var notices []peerNotice
	for _, res := range results {
		rows = append(rows, res.rows...)
		if res.notice != nil {
			notices = append(notices, *res.notice)
		}
	}

	sortRoster(rows)
	markGroups(rows)

	sources := overviewSources(rows, source)
	branches := rosterBranches(rows, branch)
	rows = filterOverview(rows, machine, source, branch)
	machines := ag.machines()

	d := overviewData{
		Rows: rows, Notices: notices, Machines: machines,
		Sources: sources, Branches: branches,
		AgentCount: len(rows), MachineCount: len(machines),
		FilterMachine: machine, FilterSource: source, FilterBranch: branch,
		RefreshSecs: refresh, RefreshOptions: refreshOptions(refresh),
		Host: ag.self, Now: now,
	}
	d.Signature = overviewSignature(d)
	return d
}

// shell builds the overview's page-shell data WITHOUT fanning out to peers: only
// the chrome the shell renders (the machine dropdown from config, the filters and
// the refresh select). The first poll fills in the rows, so a sleeping machine
// never delays the shell. Rows, Notices and Signature stay zero here.
func (ag *aggregator) shell(machine, source, branch string, refresh int, now time.Time) overviewData {
	machines := ag.machines()
	return overviewData{
		Machines: machines, MachineCount: len(machines),
		FilterMachine: machine, FilterSource: source, FilterBranch: branch,
		RefreshSecs: refresh, RefreshOptions: refreshOptions(refresh),
		Host: ag.self, Now: now,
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
// on a real change. Like viewSignature it omits purely time-derived values (idle
// counters, the last-seen clock): a peer going unreachable changes its entry and
// reason, which are hashed.
func overviewSignature(d overviewData) string {
	h := fnv.New64a()
	fmt.Fprintf(h, "a:%d|m:%d", d.AgentCount, d.MachineCount)
	for _, a := range d.Rows {
		fmt.Fprintf(h, "|r:%s:%s:%s:%d:%s:%t:%s:%d:%d:%t:%s:%s:%s:%s:%d:%t",
			a.Machine, a.SessionID, a.Status, a.StatusRank, a.Doing, a.DoingActive,
			a.CI, a.CIFails, a.CIPasses, a.CIConflict, a.CIQueue, a.CIDone,
			a.BlockedOn, a.WaitingOn, a.CIQueuePos, a.CIQueueStuck)
	}
	for _, n := range d.Notices {
		fmt.Fprintf(h, "|u:%s:%s", n.Entry, n.Reason)
	}
	return strconv.FormatUint(h.Sum64(), 16)
}

// renderOverviewRoster is the overview's swapped region (the heading, notices and
// merged roster table), returned by the poll endpoint. It renders the shared
// template set's "overviewcontent" define, reusing the dashboard's chip partials;
// no peer string becomes a CSS class (ciClass/rowClass map to closed sets and the
// model tier is derived locally). Kept as one marked function so the poll body is
// a single edit. Best-effort like the rest: an unexpected render error yields "".
func renderOverviewRoster(d overviewData) string {
	var buf bytes.Buffer
	if err := dashboardTmpl.ExecuteTemplate(&buf, "overviewcontent", d); err != nil {
		return ""
	}
	return buf.String()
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
	d := ag.shell(q.Get("machine"), q.Get("source_app"), q.Get("branch"), overviewRefresh(q), time.Now())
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
	data := ag.overview(q.Get("machine"), q.Get("source_app"), q.Get("branch"), overviewRefresh(q), time.Now())
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"signature": data.Signature,
		"html":      renderOverviewRoster(data),
		"sources":   data.Sources,
		"branches":  data.Branches,
	})
}
