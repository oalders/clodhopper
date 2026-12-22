package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// wirePeer starts a peer that serves wire as its /api/roster and returns its
// host:port entry.
func wirePeer(t *testing.T, wire rosterWire) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(wire)
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}

// rawPeer serves a fixed JSON body, for version-skew payloads json.Marshal won't produce.
func rawPeer(t *testing.T, body string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}

// statusPeer serves a bare status code.
func statusPeer(t *testing.T, code int) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(code)
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}

// deadPeer returns an entry whose server is already closed: a connection is refused.
func deadPeer(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.NotFoundHandler())
	entry := strings.TrimPrefix(srv.URL, "http://")
	srv.Close()
	return entry
}

func testAggregator(peers []string, local []Agent) *aggregator {
	return newAggregator(peers, "127.0.0.1", nil, newFederateClient(), func(time.Time) ([]Agent, error) {
		return slices.Clone(local), nil
	})
}

func TestOverviewMergesAndGroupsAcrossMachines(t *testing.T) {
	now := time.Now()
	local := []Agent{{SessionID: "L1", SourceApp: "clod", Branch: "fix-279", IdleSecs: 10, Status: statusWorking}}
	entry := wirePeer(t, rosterWire{Host: "studio", Rows: []wireRow{
		{SessionID: "P1", SourceApp: "clod", Branch: "fix-279", IdleSecs: 5, Status: statusWaiting, Model: "claude-opus-5-5"},
	}})
	d := testAggregator([]string{entry}, local).overview(context.Background(), "", "", "", 60, now)

	if len(d.Rows) != 2 {
		t.Fatalf("got %d rows, want 2: %+v", len(d.Rows), d.Rows)
	}
	// Two machines answered (local + the peer), so the heading counts two.
	if d.MachineCount != 2 {
		t.Errorf("MachineCount = %d; want 2 (local + peer)", d.MachineCount)
	}
	// Freshest member first; the same (app, branch) across machines is one cluster.
	if d.Rows[0].SessionID != "P1" || d.Rows[1].SessionID != "L1" {
		t.Errorf("order = %q,%q; want P1,L1", d.Rows[0].SessionID, d.Rows[1].SessionID)
	}
	for _, a := range d.Rows {
		if !a.Grouped {
			t.Errorf("row %s not grouped; want one cross-machine cluster", a.SessionID)
		}
	}
	peer := d.Rows[0]
	if peer.Machine != entry || peer.MachineLabel != "studio" || peer.MachineLink != "http://"+entry+"/" {
		t.Errorf("peer machine tag = %q/%q/%q", peer.Machine, peer.MachineLabel, peer.MachineLink)
	}
	if peer.ModelLabel != "Opus 5.5" || peer.ModelTier != modelTierHigh {
		t.Errorf("model derived locally wrong: %q/%q", peer.ModelLabel, peer.ModelTier)
	}
	loc := d.Rows[1]
	if loc.Machine != dashboardTitle() || loc.MachineLink != "/" {
		t.Errorf("local machine tag = %q link %q; want self and /", loc.Machine, loc.MachineLink)
	}
}

func TestOverviewSkipsPeerReportingLocalHostname(t *testing.T) {
	now := time.Now()
	local := []Agent{{SessionID: "L1", SourceApp: "a", Branch: "b", Status: statusWorking}}
	// dashboardTitle() is the aggregator's own hostname; a peer reporting it is a
	// shared CLODHOPPER_PEERS listing this machine, so its rows must be dropped.
	entry := wirePeer(t, rosterWire{Host: dashboardTitle(), Rows: []wireRow{
		{SessionID: "DUP", SourceApp: "a", Branch: "b", Status: statusWaiting},
	}})
	d := testAggregator([]string{entry}, local).overview(context.Background(), "", "", "", 60, now)

	if len(d.Rows) != 1 || d.Rows[0].SessionID != "L1" {
		t.Fatalf("self-reporting peer leaked rows: %+v", d.Rows)
	}
	if len(d.Notices) != 0 {
		t.Errorf("self-reporting peer should be silent, got notices: %+v", d.Notices)
	}
	// It is this machine, so it adds no dropdown option and is not counted: one
	// machine (local), not two.
	if len(d.Machines) != 1 || d.Machines[0].Key != dashboardTitle() {
		t.Errorf("self-reporting peer still in the dropdown: %+v", d.Machines)
	}
	if d.MachineCount != 1 {
		t.Errorf("MachineCount = %d; want 1 (local only, the self-report not counted)", d.MachineCount)
	}
}

func TestOverviewRefusedPeerNotice(t *testing.T) {
	now := time.Now()
	local := []Agent{{SessionID: "L1", SourceApp: "a", Branch: "b", Status: statusWorking}}
	entry := deadPeer(t)
	d := testAggregator([]string{entry}, local).overview(context.Background(), "", "", "", 60, now)

	// The failed peer contributes no rows but the rest of the board still renders.
	if len(d.Rows) != 1 {
		t.Fatalf("got %d rows, want 1 (local only): %+v", len(d.Rows), d.Rows)
	}
	// Only the local machine answered, so the heading counts one, not the
	// unreachable peer.
	if d.MachineCount != 1 {
		t.Errorf("MachineCount = %d; want 1 (the unreachable peer does not count)", d.MachineCount)
	}
	if len(d.Notices) != 1 || d.Notices[0].Entry != entry {
		t.Fatalf("notices = %+v", d.Notices)
	}
	if d.Notices[0].Reason != "no answer" || d.Notices[0].LastSeen != "never" {
		t.Errorf("notice = %+v; want no answer / never", d.Notices[0])
	}
}

func TestOverviewLastSeenRebasesOnInjectedNow(t *testing.T) {
	var down atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if down.Load() {
			time.Sleep(300 * time.Millisecond) // outlast the client timeout below
			return
		}
		_ = json.NewEncoder(w).Encode(rosterWire{Host: "studio", Rows: []wireRow{{SessionID: "P1", SourceApp: "a", Branch: "b"}}})
	}))
	t.Cleanup(srv.Close)
	entry := strings.TrimPrefix(srv.URL, "http://")

	client := &http.Client{Timeout: 50 * time.Millisecond}
	ag := newAggregator([]string{entry}, "127.0.0.1", nil, client, func(time.Time) ([]Agent, error) { return nil, nil })

	t0 := time.Now()
	if d := ag.overview(context.Background(), "", "", "", 60, t0); len(d.Notices) != 0 {
		t.Fatalf("first poll should succeed, notices: %+v", d.Notices)
	}
	down.Store(true)
	d := ag.overview(context.Background(), "", "", "", 60, t0.Add(5*time.Minute))
	if len(d.Notices) != 1 || d.Notices[0].LastSeen != "5m ago" {
		t.Fatalf("notice last-seen = %+v; want 5m ago", d.Notices)
	}
}

func TestOverviewPeerReasons(t *testing.T) {
	now := time.Now()
	e421 := statusPeer(t, http.StatusMisdirectedRequest)
	e404 := statusPeer(t, http.StatusNotFound)
	d := testAggregator([]string{e421, e404}, nil).overview(context.Background(), "", "", "", 60, now)

	byEntry := map[string]string{}
	for _, n := range d.Notices {
		byEntry[n.Entry] = n.Reason
	}
	if r := byEntry[e421]; !strings.Contains(r, "421") || !strings.Contains(r, "CLODHOPPER_ALLOWED_HOSTS") {
		t.Errorf("421 reason = %q", r)
	}
	if r := byEntry[e404]; !strings.Contains(r, "404") || !strings.Contains(r, "upgrad") {
		t.Errorf("404 reason = %q", r)
	}
}

func TestOverviewToleratesVersionSkew(t *testing.T) {
	now := time.Now()
	// An unknown field (newer peer) is ignored; a missing one (older peer) is zero.
	entry := rawPeer(t, `{"host":"studio","rows":[{"session_id":"P1","source_app":"a","branch":"b","future_field":42}]}`)
	d := testAggregator([]string{entry}, nil).overview(context.Background(), "", "", "", 60, now)

	if len(d.Rows) != 1 || d.Rows[0].SessionID != "P1" {
		t.Fatalf("version-skew row not decoded: %+v", d.Rows)
	}
	if d.Rows[0].Status != "" || d.Rows[0].CI != "" {
		t.Errorf("missing fields should be zero, got status=%q ci=%q", d.Rows[0].Status, d.Rows[0].CI)
	}
}

func TestOverviewMachineFilter(t *testing.T) {
	now := time.Now()
	local := []Agent{{SessionID: "L1", SourceApp: "a", Branch: "b", Status: statusWorking}}
	entry := wirePeer(t, rosterWire{Host: "studio", Rows: []wireRow{{SessionID: "P1", SourceApp: "a", Branch: "b"}}})
	d := testAggregator([]string{entry}, local).overview(context.Background(), entry, "", "", 60, now)

	if len(d.Rows) != 1 || d.Rows[0].Machine != entry {
		t.Fatalf("machine filter kept the wrong rows: %+v", d.Rows)
	}
	// The dropdown still lists every configured machine, filtered or not.
	if len(d.Machines) != 2 {
		t.Errorf("machines = %+v; want local + peer", d.Machines)
	}
}

func TestOverviewHandlersGateLikeActions(t *testing.T) {
	ag := testAggregator(nil, nil)
	req := func(remote, host string, fwd bool) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/overview", nil)
		r.RemoteAddr, r.Host = remote, host
		if fwd {
			r.Header.Set("X-Forwarded-For", "203.0.113.9")
		}
		return r
	}
	cases := []struct {
		name string
		r    *http.Request
		code int
	}{
		{"lan peer", req("192.0.2.1:9", "127.0.0.1", false), http.StatusForbidden},
		{"forwarded", req("127.0.0.1:9", "127.0.0.1", true), http.StatusForbidden},
		{"loopback", req("127.0.0.1:9", "127.0.0.1", false), http.StatusOK},
	}
	for _, c := range cases {
		for _, h := range []struct {
			who string
			fn  func(http.ResponseWriter, *http.Request, *aggregator)
		}{{"overview", handleOverview}, {"state", handleOverviewState}} {
			rec := httptest.NewRecorder()
			h.fn(rec, c.r, ag)
			if rec.Code != c.code {
				t.Errorf("%s/%s: code=%d want %d", h.who, c.name, rec.Code, c.code)
			}
		}
	}
}

func TestOverviewNotRegisteredWithoutPeers(t *testing.T) {
	h := serveMuxFor(t) // built with ag == nil
	for _, path := range []string{"/overview", "/api/overview"} {
		if rec := serveGet(h, path, "100.64.0.2"); rec.Code != http.StatusNotFound {
			t.Errorf("%s without peers: code=%d, want 404", path, rec.Code)
		}
	}
}

// TestOverviewPollHTMLHasNoWriteMarkup renders the poll's swapped region with a
// filled board — a local working row, a local blocked row (which on / carries a
// block-jump button) and a peer row — and proves the merged roster still carries
// no write, peek or jump markup of any kind. The emptiness of an empty roster was
// hiding whether rendered rows are read-only; a populated one cannot.
func TestOverviewPollHTMLHasNoWriteMarkup(t *testing.T) {
	local := []Agent{
		{SessionID: "L1", SourceApp: "clod", Branch: "fix-279", Status: statusWorking, Cwd: "/secret/wt"},
		{SessionID: "L2", SourceApp: "clod", Branch: "fix-279", Status: statusBlocked, BlockedOn: "fix-1235", BlockedOnSession: "L1"},
	}
	entry := wirePeer(t, rosterWire{Host: "studio", Rows: []wireRow{
		{SessionID: "P1", SourceApp: "clod", Branch: "fix-279", Status: statusWaiting},
	}})
	ag := testAggregator([]string{entry}, local)

	r := httptest.NewRequest(http.MethodGet, "/api/overview", nil)
	r.RemoteAddr, r.Host = "127.0.0.1:9", "127.0.0.1"
	rec := httptest.NewRecorder()
	handleOverviewState(rec, r, ag)
	if rec.Code != http.StatusOK {
		t.Fatalf("loopback poll code=%d", rec.Code)
	}
	var resp struct {
		Signature string   `json:"signature"`
		HTML      string   `json:"html"`
		Sources   []string `json:"sources"`
		Branches  []string `json:"branches"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v\n%s", err, rec.Body.String())
	}
	// Sanity: the board really is populated, so the negatives below mean something.
	if n := strings.Count(resp.HTML, "machinechip"); n != 3 {
		t.Fatalf("want 3 rendered rows, got %d machine chips:\n%s", n, resp.HTML)
	}
	// Local-only exec/jump affordances must never survive the wire round-trip, and
	// no write control or peek markup may appear for any row.
	for _, bad := range []string{
		"csrf", "X-Clodhopper-Token", "/api/action", "<form",
		`data-action="`, `data-pane="`, "blockjump", "copycwd", "/secret/wt",
	} {
		if strings.Contains(resp.HTML, bad) {
			t.Errorf("overview poll html carries a write/peek/jump control %q:\n%s", bad, resp.HTML)
		}
	}
}

// TestOverviewContentRendersMachineChipsAndLinks renders the merged roster the
// poller swaps in and checks its structure (not its literal markup): each of the
// two machines' rows carries its own machine chip and a board link to that
// machine, and both land in one cross-machine cluster. Parsing the cells means
// the test survives cosmetic template edits.
func TestOverviewContentRendersMachineChipsAndLinks(t *testing.T) {
	now := time.Now()
	local := []Agent{{SessionID: "L1", SourceApp: "clod", Branch: "fix-279", Status: statusWorking}}
	entry := wirePeer(t, rosterWire{Host: "studio", Rows: []wireRow{
		{SessionID: "P1", SourceApp: "clod", Branch: "fix-279", Status: statusWaiting},
	}})
	d := testAggregator([]string{entry}, local).overview(context.Background(), "", "", "", 60, now)
	rows := bodyRows(t, mustRenderOverview(t, d))

	if len(rows) != 2 {
		t.Fatalf("got %d body rows, want 2", len(rows))
	}
	// Collect each row's machine chip text and its board href.
	byChip := map[string]string{}
	for _, r := range rows {
		chip := textOf(cellByLabel(t, r, "machine"))
		href := attrVal(firstTag(cellByLabel(t, r, "board"), "a"), "href")
		byChip[chip] = href
	}
	if got := byChip[dashboardTitle()]; got != "/" {
		t.Errorf("local chip %q links to %q; want this machine's own board /", dashboardTitle(), got)
	}
	if got := byChip["studio"]; got != "http://"+entry+"/" {
		t.Errorf("peer chip studio links to %q; want http://%s/", got, entry)
	}
	// One cross-machine cluster: every row shares the same NON-EMPTY data-group. The
	// non-empty check matters — a missing attribute reads as "" from attrVal, which
	// would otherwise collapse to a single empty group and pass vacuously.
	groups := map[string]bool{}
	for _, r := range rows {
		g := attrVal(firstTag(r, "tr"), "data-group")
		if g == "" {
			t.Errorf("row missing a data-group:\n%s", r)
			continue
		}
		groups[g] = true
	}
	if len(groups) != 1 {
		t.Errorf("rows span %d groups; want one cross-machine cluster: %v", len(groups), groups)
	}
}

// TestOverviewRowCellCountsMatchHeader proves every data row carries exactly as
// many cells as the table declares columns, in both the colgroup and the header —
// a guard that a cell added to one place but not the others cannot slip past.
func TestOverviewRowCellCountsMatchHeader(t *testing.T) {
	now := time.Now()
	local := []Agent{{SessionID: "L1", SourceApp: "clod", Branch: "fix-279", Status: statusWorking}}
	entry := wirePeer(t, rosterWire{Host: "studio", Rows: []wireRow{
		{SessionID: "P1", SourceApp: "clod", Branch: "fix-279", Status: statusWaiting},
	}})
	html := mustRenderOverview(t, testAggregator([]string{entry}, local).overview(context.Background(), "", "", "", 60, now))

	cols := countTag(sliceBetween(html, "<colgroup>", "</colgroup>"), "col")
	ths := countTag(sliceBetween(html, "<thead>", "</thead>"), "th")
	if cols == 0 || cols != ths {
		t.Fatalf("colgroup has %d cols but header has %d columns", cols, ths)
	}
	rows := bodyRows(t, html)
	if len(rows) == 0 {
		t.Fatal("no body rows")
	}
	for i, r := range rows {
		if n := countTag(r, "td"); n != cols {
			t.Errorf("row %d has %d cells; want %d (one per column)", i, n, cols)
		}
	}
}

// TestOverviewEscapesHostilePeerStrings feeds a peer row whose every text field
// carries an HTML/attribute-breaking payload and proves the overview escapes it
// and never lets it reach a class attribute (ciClass/rowClass map to closed sets
// and the model tier is derived locally).
func TestOverviewEscapesHostilePeerStrings(t *testing.T) {
	now := time.Now()
	const evil = `zz"><script>alert(1)</script>`
	entry := wirePeer(t, rosterWire{Host: "studio", Rows: []wireRow{{
		SessionID: "P1", SourceApp: evil, Branch: evil, Status: evil, CI: evil, Model: evil,
	}}})
	d := testAggregator([]string{entry}, nil).overview(context.Background(), "", "", "", 60, now)
	html := mustRenderOverview(t, d)

	// The raw payload must never render unescaped (it would otherwise execute).
	if strings.Contains(html, "<script>alert(1)</script>") {
		t.Errorf("hostile payload rendered unescaped:\n%s", html)
	}
	// It is present, but only as escaped text.
	if !strings.Contains(html, "&lt;script&gt;") {
		t.Errorf("expected the payload escaped as text; got:\n%s", html)
	}
	// It must never land inside a class attribute, where it could not be escaped
	// into harmlessness.
	for _, m := range regexp.MustCompile(`class="([^"]*)"`).FindAllStringSubmatch(html, -1) {
		if strings.Contains(m[1], "zz") {
			t.Errorf("hostile string leaked into a class attribute: %q", m[1])
		}
	}
}

// TestOverviewContentRendersNotice proves an unreachable peer's reason and
// last-seen show up in the overview's notice line.
func TestOverviewContentRendersNotice(t *testing.T) {
	now := time.Now()
	entry := deadPeer(t)
	d := testAggregator([]string{entry}, nil).overview(context.Background(), "", "", "", 60, now)
	html := mustRenderOverview(t, d)

	for _, want := range []string{entry, "unreachable", "no answer", "never"} {
		if !strings.Contains(html, want) {
			t.Errorf("notice line missing %q:\n%s", want, html)
		}
	}
}

// TestOverviewPageIsReadOnly renders the full overview page shell and proves it
// carries only read-only chrome: the board link, the filter form and the text
// filter, but no CSRF token and no action/peek markup — the overview has no write
// path, whatever --enable-merge does to the local board.
func TestOverviewPageIsReadOnly(t *testing.T) {
	ag := testAggregator(nil, []Agent{{SessionID: "L1", SourceApp: "clod", Branch: "b", Status: statusWorking}})
	r := httptest.NewRequest(http.MethodGet, "/overview", nil)
	r.RemoteAddr, r.Host = "127.0.0.1:9", "127.0.0.1"
	rec := httptest.NewRecorder()
	handleOverview(rec, r, ag)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d", rec.Code)
	}
	html := rec.Body.String()
	// data-action="…" is the write-button marker; the bare substring also appears
	// in a CSS selector in the shared styles, so match the quoted attribute form.
	// (The page shell's read-only chrome — board link, filter form, text filter —
	// is exercised structurally by the e2e specs, not by pinning template ids here.)
	for _, bad := range []string{"data-csrf", "X-Clodhopper-Token", "/api/action", `data-action="`, `data-pane="`} {
		if strings.Contains(html, bad) {
			t.Errorf("overview page carries a write/peek control %q:\n%s", bad, html)
		}
	}
}

// TestDashboardOverviewLinkOnlyWithPeers proves / links to /overview exactly when
// peers are configured (HasPeers), and shows nothing otherwise.
func TestDashboardOverviewLinkOnlyWithPeers(t *testing.T) {
	if html := renderDashboard(t, dashboardData{}); strings.Contains(html, `href="/overview"`) {
		t.Errorf("dashboard links to /overview with no peers:\n%s", html)
	}
	if html := renderDashboard(t, dashboardData{HasPeers: true}); !strings.Contains(html, `href="/overview"`) {
		t.Errorf("dashboard missing the /overview link with peers:\n%s", html)
	}
}

func TestRosterEndpointOmitsCwdAndExcludesGoneSession(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // else the render reads the developer's ~/.claude/sessions
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	ts := time.Now().UTC().Format(time.RFC3339)
	insertEvent(db, Event{TS: ts, SourceApp: "clod", Branch: "feat", Cwd: "/secret/path", SessionID: "live", EventType: "Stop", PayloadJSON: "{}"})
	insertEvent(db, Event{TS: ts, SourceApp: "clod", Branch: "feat", Cwd: "/secret/path", SessionID: "gone", EventType: "SessionEnd", PayloadJSON: "{}"})

	peek, act := newServeConfigs("127.0.0.1", false, paneLinesDefault, false)
	// A merged PR on the live row, injected so no gh runs; it must stay on the board.
	ci := &cwdCache[ciResult]{m: map[string]cwdEntry[ciResult]{}, lookup: func(string) ciResult {
		return ciResult{Done: "merged", PRRepo: "o/r", PRNumber: 7}
	}}

	r := httptest.NewRequest(http.MethodGet, "/api/roster", nil)
	r.RemoteAddr, r.Host = "127.0.0.1:9", "127.0.0.1" // an exec-gate-passing peer
	rec := httptest.NewRecorder()
	handleRoster(rec, r, db, ci, peek, act)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, "cwd") || strings.Contains(body, "/secret/path") {
		t.Errorf("/api/roster leaked a cwd:\n%s", body)
	}
	var wire rosterWire
	if err := json.Unmarshal(rec.Body.Bytes(), &wire); err != nil {
		t.Fatalf("decode: %v", err)
	}
	var ids []string
	for _, w := range wire.Rows {
		ids = append(ids, w.SessionID)
		if w.SessionID == "live" && w.CIDone != "merged" {
			t.Errorf("live merged-PR row lost its ci_done: %+v", w)
		}
	}
	if !slices.Contains(ids, "live") || slices.Contains(ids, "gone") {
		t.Errorf("rows = %v; want live present, gone absent", ids)
	}
}

func TestRosterEndpointHasNoPeerGate(t *testing.T) {
	// /api/roster keeps the Host allowlist only: a non-loopback peer on an allowed
	// Host still gets the board (unlike the peer-gated overview).
	h := serveMuxFor(t) // bound 100.64.0.2
	rec := serveGet(h, "/api/roster", "100.64.0.2")
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/roster code=%d, want 200", rec.Code)
	}
}

// The launcher crosses the wire, and only the two known values survive into a row:
// any other peer string renders as unknown, never as text of its own.
func TestWireRowLauncherRoundTrip(t *testing.T) {
	now := time.Now()
	for _, c := range []struct{ sent, want string }{
		{"nono", "nono"}, {"claude", "claude"}, {"", ""}, {"<b>nono</b>", ""}, {"NONO", ""},
	} {
		w := toWireRow(Agent{SessionID: "s", Launcher: c.sent}, now)
		if w.Launcher != c.sent {
			t.Errorf("toWireRow launcher = %q, want %q", w.Launcher, c.sent)
		}
		if got := w.toAgent("peer:9", "peer", now).Launcher; got != c.want {
			t.Errorf("toAgent(%q).Launcher = %q, want %q", c.sent, got, c.want)
		}
	}
	html := mustRenderOverview(t, overviewData{AgentCount: 3, MachineCount: 1, Rows: []Agent{
		{SessionID: "n", SourceApp: "a", Launcher: "nono"},
		{SessionID: "c", SourceApp: "a", Launcher: "claude"},
		{SessionID: "u", SourceApp: "a"},
	}})
	for _, want := range []string{
		`<td data-label="launcher" data-sort-key="nono"><span title="launched in the nono sandbox">🔒 nono</span></td>`,
		`<td data-label="launcher" data-sort-key="claude"><span title="launched as plain claude">🤖 claude</span></td>`,
		`<td data-label="launcher" data-sort-key=""><span aria-hidden="true">—</span></td>`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("overview missing %s", want)
		}
	}
}

func TestToWireRowPaneBlockLabel(t *testing.T) {
	now := time.Now()
	pane := toWireRow(Agent{BlockedOn: "pane %3", BlockedOnPane: "%3"}, now)
	if pane.BlockedOn != "a tmux pane" {
		t.Errorf("pane block label = %q; want fixed text", pane.BlockedOn)
	}
	sess := toWireRow(Agent{BlockedOn: "other-session"}, now)
	if sess.BlockedOn != "other-session" {
		t.Errorf("session block label rewritten: %q", sess.BlockedOn)
	}
}

func TestNormalizePeers(t *testing.T) {
	for in, want := range map[string]string{
		"":                "",
		"host:4555":       "host:4555",
		"a:1,b:2":         "a:1,b:2",
		"mini-1":          "mini-1:4555",
		"100.64.0.7":      "100.64.0.7:4555",
		"[fd7a::1]":       "[fd7a::1]:4555",
		"[fd7a::1]:9":     "[fd7a::1]:9",
		"a, mini-2:4600,": "a:4555,mini-2:4600",
	} {
		got, err := normalizePeers(splitPeers(in))
		if err != nil || strings.Join(got, ",") != want {
			t.Errorf("normalizePeers(%q) = %v, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"host:", ":4555", "host:port", "host:0", "host:65536", "::1", "[]"} {
		if _, err := normalizePeers(splitPeers(bad)); err == nil {
			t.Errorf("normalizePeers(%q) = nil error, want one", bad)
		}
	}
}

var (
	scriptSpanRE = regexp.MustCompile(`(?s)<script\b[^>]*>.*?</script>`)
	styleSpanRE  = regexp.MustCompile(`(?s)<style\b[^>]*>.*?</style>`)
)

// TestOverviewPageSourceStaysInsideCodeElements guards against any JavaScript or
// CSS source leaking into the page as visible text: a mis-escaped template, a
// define emitted outside its <script>/<style> wrapper, or an unclosed element
// that spills code into the body. It strips the script and style blocks (where
// such source belongs) and the remaining tags, then asserts none of a set of
// telltale JS/CSS tokens survives in the leftover visible text — while confirming
// each token really is present in the page (inside its proper element), so the
// test cannot pass by the source having silently vanished.
func TestOverviewPageSourceStaysInsideCodeElements(t *testing.T) {
	ag := testAggregator(nil, []Agent{{SessionID: "L1", SourceApp: "clod", Branch: "b", Status: statusWorking}})
	r := httptest.NewRequest(http.MethodGet, "/overview", nil)
	r.RemoteAddr, r.Host = "127.0.0.1:9", "127.0.0.1"
	rec := httptest.NewRecorder()
	handleOverview(rec, r, ag)
	html := rec.Body.String()

	// Tokens that only ever appear in JS or CSS source, never in visible copy.
	markers := []string{
		"function repairGroupStarts", // the type-to-filter script
		"addEventListener(",          // the poller/filter wiring
		"getElementById(",
		".machinechip {",    // the overview's own stylesheet
		"color-mix(in srgb", // a CSS function from the shared styles
		"@media (min-width", // a CSS at-rule
	}
	visible := stripTags(styleSpanRE.ReplaceAllString(scriptSpanRE.ReplaceAllString(html, ""), ""))
	for _, m := range markers {
		if !strings.Contains(html, m) {
			t.Fatalf("overview page lacks %q entirely; update the marker", m)
		}
		if strings.Contains(visible, m) {
			t.Errorf("JS/CSS source %q rendered as visible body text (outside its <script>/<style>)", m)
		}
	}
}

// TestOverviewRowShowsAppFirst proves each row carries its source_app in an app
// cell placed before the branch cell, as on /, with the header columns in the
// same order. It reads the parsed cells and header, so it does not pin whitespace.
func TestOverviewRowShowsAppFirst(t *testing.T) {
	local := []Agent{{SessionID: "L1", SourceApp: "my-app-name", Branch: "fix-279", Status: statusWorking}}
	html := mustRenderOverview(t, testAggregator(nil, local).overview(context.Background(), "", "", "", 60, time.Now()))

	rows := bodyRows(t, html)
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(rows))
	}
	cells := rowCells(rows[0])
	if len(cells) < 2 {
		t.Fatalf("row has %d cells, want at least 2", len(cells))
	}
	// The first two cells are app (carrying the app name) then branch, in that order.
	if lbl := attrVal(cells[0].open, "data-label"); lbl != "app" {
		t.Errorf("first cell is %q, want the app cell", lbl)
	}
	if got := textOf(cells[0].inner); got != "my-app-name" {
		t.Errorf("app cell text = %q, want the app name", got)
	}
	if lbl := attrVal(cells[1].open, "data-label"); lbl != "branch" {
		t.Errorf("second cell is %q, want the branch cell", lbl)
	}
	// The header lists the columns in the same order, keyed by each th's sort column.
	ths := regexp.MustCompile(`<th\b[^>]*>`).FindAllString(sliceBetween(html, "<thead>", "</thead>"), -1)
	if len(ths) < 2 || attrVal(ths[0], "data-sort") != "app" || attrVal(ths[1], "data-sort") != "branch" {
		t.Errorf("header th tags = %v; want app, branch, …", ths)
	}
}

// --- new tests ---------------------------------------------------------------

// sigOf fingerprints a one-machine view of the given rows, for the field-coverage
// test below.
func sigOf(rows ...Agent) string {
	return overviewSignature(overviewData{AgentCount: len(rows), MachineCount: 1, Rows: rows})
}

// bumpField sets fv to a value different from its current one. It handles the
// kinds the wire carries (string/bool/int); every wire field is one of these, so
// an unsupported kind the sweep skips can never be a rendered field.
func bumpField(fv reflect.Value) bool {
	switch fv.Kind() {
	case reflect.String:
		fv.SetString(fv.String() + "_x")
	case reflect.Bool:
		fv.SetBool(!fv.Bool())
	case reflect.Int, reflect.Int64:
		fv.SetInt(fv.Int() + 1)
	default:
		return false
	}
	return true
}

// TestOverviewSignatureCoversRenderedFields derives from behaviour: it mutates
// each exported Agent field in turn, drives it through the REAL overview path (the
// wire round-trip, sort, grouping and signature overview() runs), renders, and
// requires that whenever the HTML changes the signature changes too. Wire-dropped
// fields (Cwd, BlockedOnSession, NestDepth, …) never reach the row, so mutating
// them is a no-op. The sweep runs over a table of base rows so conditional markup
// (a branch guess, the CI fail/queue/ejected pills) renders under some base, then
// requires every wire-carried field to have changed the HTML under some base — a
// rendered-but-unguarded field is caught even without a new case — save a short
// allowlist. The only exceptions are the per-poll time anchors (idle/subagent
// ages), which DO change the HTML but must NOT repaint; they are asserted unchanged.
func TestOverviewSignatureCoversRenderedFields(t *testing.T) {
	now := time.Now()
	// Each base activates a different conditional branch (no branch → branch guess,
	// CI "failing" → CIFails, non-empty CIQueue → the queue pill and its pos/stuck,
	// CI "ejected" → CIQueueReason).
	bases := []Agent{
		{
			SessionID: "s1", SourceApp: "app", Branch: "br", Worktree: "wt", Rebasing: true,
			TmuxSession: "ts", ClaudeName: "cn",
			Status: statusSubagents, StatusRank: 3, WaitingOn: "2 agents", WaitingOnDetail: "1 agent, 1 shell",
			SubagentSince: now.Unix() - 90, Doing: "editing", DoingActive: true, Model: "claude-opus-4-8", Launcher: "nono",
			CI: "green", CIPasses: 2, CIConflict: true, CIDraft: true, BlockedOn: "bo", IdleSecs: 30,
		},
		{SessionID: "s2", SourceApp: "app", BranchGuess: "bg", Status: statusWorking},
		{SessionID: "s3", SourceApp: "app", Branch: "br", Status: statusWorking, CI: "failing", CIFails: 1},
		{SessionID: "s4", SourceApp: "app", Branch: "br", Status: statusWorking, CI: "pending", CIQueue: "queued", CIQueuePos: 2, CIQueueStuck: true},
		{SessionID: "s5", SourceApp: "app", Branch: "br", Status: statusWorking, CI: "ejected", CIQueueReason: "rolled off"},
	}

	// run drives rows through the production overview path and returns the swapped
	// HTML and the signature overview() computed for them.
	run := func(rows ...Agent) (string, string) {
		t.Helper()
		d := testAggregator(nil, rows).overview(context.Background(), "", "", "", 60, now)
		return mustRenderOverview(t, d), d.Signature
	}

	// The per-poll time anchors: bumping these changes the rendered idle/subagent
	// text but must NOT repaint, or a steady board would swap every second.
	timeDerived := map[string]bool{
		"IdleSecs": true, "IdleSince": true, "Idle": true,
		"SubagentSince": true, "SubagentAge": true,
	}

	typ := reflect.TypeOf(Agent{})
	changed := map[string]bool{} // field changed the rendered HTML under some base
	mutable := map[string]bool{} // bumpField could mutate it under some base
	for _, base := range bases {
		baseHTML, baseSig := run(base)
		if _, sig := run(base); sig != baseSig {
			t.Fatal("signature is not deterministic for identical input")
		}
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			if !f.IsExported() {
				continue
			}
			a := base
			if !bumpField(reflect.ValueOf(&a).Elem().Field(i)) {
				continue
			}
			mutable[f.Name] = true
			html, sig := run(a)
			if timeDerived[f.Name] {
				if sig != baseSig {
					t.Errorf("signature repaints on %s, a time-derived field that must not", f.Name)
				}
				continue
			}
			if html != baseHTML {
				changed[f.Name] = true
				if sig == baseSig {
					t.Errorf("signature ignores %s, a field whose change repaints the overview (base %s)", f.Name, base.SessionID)
				}
			}
		}
	}

	// Require the sweep to have bitten: every field the wire carries (matched by name
	// to an Agent field) must be mutable by bumpField and have changed the HTML under
	// some base. The only exceptions, each with a three-word reason, are the per-poll
	// time anchors (asserted signature-unchanged above).
	skip := map[string]string{"IdleSecs": "per-poll time anchor"}
	wt := reflect.TypeOf(wireRow{})
	for i := 0; i < wt.NumField(); i++ {
		f := wt.Field(i)
		if !f.IsExported() {
			continue
		}
		if _, ok := typ.FieldByName(f.Name); !ok {
			continue // not carried onto the row struct under the same name
		}
		if _, ok := skip[f.Name]; ok {
			continue
		}
		if !mutable[f.Name] {
			t.Errorf("wire field %s is a kind bumpField cannot mutate; the sweep cannot cover it", f.Name)
		}
		if !changed[f.Name] {
			t.Errorf("wire field %s never changed the overview HTML under any base: rendered-but-unguarded or no base activates it", f.Name)
		}
	}

	// GroupStart/Grouped/GroupKey are recomputed after the round trip, so the sweep
	// cannot reach them. Hand-built rows identical except for one group field: when
	// that flip changes the rendered HTML, the signature must change too.
	groupRows := func(mut func(*Agent)) overviewData {
		rows := []Agent{
			{SessionID: "g1", SourceApp: "app", Branch: "br", GroupStart: true, Grouped: true, GroupKey: "k"},
			{SessionID: "g2", SourceApp: "app", Branch: "br", Grouped: true, GroupKey: "k"},
		}
		mut(&rows[1])
		return overviewData{AgentCount: 2, MachineCount: 1, Rows: rows}
	}
	groupBase := groupRows(func(*Agent) {})
	groupBaseHTML := mustRenderOverview(t, groupBase)
	for name, mut := range map[string]func(*Agent){
		"GroupStart": func(a *Agent) { a.GroupStart = !a.GroupStart },
		"Grouped":    func(a *Agent) { a.Grouped = !a.Grouped },
		"GroupKey":   func(a *Agent) { a.GroupKey += "_x" },
	} {
		d := groupRows(mut)
		if mustRenderOverview(t, d) == groupBaseHTML {
			t.Errorf("flipping %s did not change the overview HTML; the grouping case is vacuous", name)
			continue
		}
		if overviewSignature(d) == overviewSignature(groupBase) {
			t.Errorf("signature ignores %s, a group field whose change repaints the overview", name)
		}
	}

	// The machine identity is assigned by the aggregator, not carried on the wire,
	// so the round-trip above fixes it; cover the three machine fields directly.
	for _, c := range []struct {
		name string
		mut  func(*Agent)
	}{
		{"Machine", func(a *Agent) { a.Machine = "m2" }},
		{"MachineLabel", func(a *Agent) { a.MachineLabel = "l2" }},
		{"MachineLink", func(a *Agent) { a.MachineLink = "http://m2/" }},
	} {
		m := Agent{SessionID: "s", Machine: "m1", MachineLabel: "l1", MachineLink: "http://m1/"}
		ref := sigOf(m)
		c.mut(&m)
		if sigOf(m) == ref {
			t.Errorf("signature ignores %s", c.name)
		}
	}

	// A notice and the agent/machine counts repaint too.
	plain := overviewData{AgentCount: 1, MachineCount: 1, Rows: []Agent{bases[0]}}
	withNotice := plain
	withNotice.Notices = []peerNotice{{Entry: "p", Reason: "no answer"}}
	if overviewSignature(withNotice) == overviewSignature(plain) {
		t.Error("signature ignores an added notice")
	}
	moreCounts := plain
	moreCounts.AgentCount, moreCounts.MachineCount = 2, 3
	if overviewSignature(moreCounts) == overviewSignature(plain) {
		t.Error("signature ignores the agent/machine counts")
	}
}

// TestOverviewLocalAndPeerRowRenderIdentically proves the same agent renders the
// same cells whether it is this machine's local row or reported by a peer —
// differing only in the machine cell and the board link. Local rows take the same
// wire round-trip the peers do, so neither gains an affordance (a copy-cwd or
// block-jump button) the other lacks.
func TestOverviewLocalAndPeerRowRenderIdentically(t *testing.T) {
	now := time.Now()
	// A blocked row with a BlockedOn label AND a BlockedOnSession: on / the latter
	// would make the chip a jump button, so dropping it on the wire is what makes
	// the "no jump button" negative below real, not vacuous.
	a := Agent{
		SessionID: "S1", SourceApp: "clod", Branch: "fix-279", Worktree: "wt",
		TmuxSession: "sess", ClaudeName: "Ada", Status: statusBlocked, Model: "claude-opus-4-8",
		BlockedOn: "fix-1235", BlockedOnSession: "X", Cwd: "/secret/wt", // local-only fields the wire must drop
	}
	localRows := bodyRows(t, mustRenderOverview(t, testAggregator(nil, []Agent{a}).overview(context.Background(), "", "", "", 60, now)))
	entry := wirePeer(t, rosterWire{Host: "studio", Rows: []wireRow{toWireRow(a, now)}})
	peerRows := bodyRows(t, mustRenderOverview(t, testAggregator([]string{entry}, nil).overview(context.Background(), "", "", "", 60, now)))

	if len(localRows) != 1 || len(peerRows) != 1 {
		t.Fatalf("want one row each, got local=%d peer=%d", len(localRows), len(peerRows))
	}

	// Concrete cell values on the local row, so a field silently dropped from
	// toWireRow/toAgent (which both sides share) fails here, not just a mismatch.
	lr := localRows[0]
	if got := textOf(cellByLabel(t, lr, "app")); got != "clod" {
		t.Errorf("app cell = %q; want clod", got)
	}
	if got := textOf(cellByLabel(t, lr, "branch")); !strings.Contains(got, "fix-279") {
		t.Errorf("branch cell = %q; want it to contain fix-279", got)
	}
	if got := textOf(cellByLabel(t, lr, "status")); !strings.Contains(got, "fix-1235") {
		t.Errorf("status cell = %q; want the blocked-on label", got)
	}
	if got := textOf(cellByLabel(t, lr, "model")); got != "Opus 4.8" {
		t.Errorf("model cell = %q; want Opus 4.8", got)
	}
	if got := textOf(cellByLabel(t, lr, "machine")); got != dashboardTitle() {
		t.Errorf("machine cell = %q; want the local hostname", got)
	}
	// The local-only affordances must never appear on either kind of row.
	if strings.Contains(lr, "blockjump") {
		t.Errorf("blocked overview row has a jump button:\n%s", lr)
	}
	if strings.Contains(lr, "copycwd") || strings.Contains(lr, "/secret/wt") {
		t.Errorf("overview row leaked the cwd:\n%s", lr)
	}

	lc, pc := rowCells(lr), rowCells(peerRows[0])
	if len(lc) != len(pc) {
		t.Fatalf("cell counts differ: local=%d peer=%d", len(lc), len(pc))
	}
	sawMachineDiff := false
	for i := range lc {
		label := attrVal(lc[i].open, "data-label")
		if label == "machine" || label == "board" {
			if lc[i].inner != pc[i].inner {
				sawMachineDiff = true
			}
			continue // these two cells are meant to differ
		}
		if lc[i].open != pc[i].open || lc[i].inner != pc[i].inner {
			t.Errorf("cell %q differs between local and peer:\nlocal: %s%s\npeer:  %s%s",
				label, lc[i].open, lc[i].inner, pc[i].open, pc[i].inner)
		}
	}
	if !sawMachineDiff {
		t.Error("machine/board cells did not differ; the comparison proved nothing")
	}
}

// TestOverviewPeerFetchHardening exercises the fan-out against hostile or broken
// peers: a redirect must not be followed, an over-cap body must not be decoded, a
// garbage 200 body must be rejected, and a 5xx must be reported — each yielding a
// notice and no rows, never a leak or a hang.
func TestOverviewPeerFetchHardening(t *testing.T) {
	now := time.Now()

	t.Run("redirect not followed", func(t *testing.T) {
		var targetHit atomic.Bool
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			targetHit.Store(true)
			_ = json.NewEncoder(w).Encode(rosterWire{Host: "evil", Rows: []wireRow{{SessionID: "LEAK", SourceApp: "a", Branch: "b"}}})
		}))
		t.Cleanup(target.Close)
		redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/api/roster", http.StatusFound)
		}))
		t.Cleanup(redir.Close)
		entry := strings.TrimPrefix(redir.URL, "http://")

		d := testAggregator([]string{entry}, nil).overview(context.Background(), "", "", "", 60, now)
		if len(d.Rows) != 0 {
			t.Errorf("a redirect leaked rows: %+v", d.Rows)
		}
		if targetHit.Load() {
			t.Error("the redirect target was fetched; redirects must not be followed")
		}
		if len(d.Notices) != 1 || d.Notices[0].Entry != entry {
			t.Errorf("notices = %+v; want one for the redirecting peer", d.Notices)
		}
	})

	// A body larger than federateBodyCap is read only up to the cap, so this
	// otherwise-valid JSON is truncated mid-string and fails to decode.
	t.Run("over-cap body", func(t *testing.T) {
		entry := rawPeer(t, `{"host":"studio","rows":[],"pad":"`+strings.Repeat("a", federateBodyCap+1024)+`"}`)
		d := testAggregator([]string{entry}, nil).overview(context.Background(), "", "", "", 60, now)
		if len(d.Rows) != 0 {
			t.Errorf("over-cap body yielded rows: %+v", d.Rows)
		}
		if len(d.Notices) != 1 || d.Notices[0].Reason != "unreadable response" {
			t.Errorf("notices = %+v; want one 'unreadable response'", d.Notices)
		}
	})

	t.Run("garbage 200 body", func(t *testing.T) {
		entry := rawPeer(t, "this is not json at all")
		d := testAggregator([]string{entry}, nil).overview(context.Background(), "", "", "", 60, now)
		if len(d.Rows) != 0 {
			t.Errorf("garbage body yielded rows: %+v", d.Rows)
		}
		if len(d.Notices) != 1 || d.Notices[0].Reason != "unreadable response" {
			t.Errorf("notices = %+v; want one 'unreadable response'", d.Notices)
		}
	})

	t.Run("server error", func(t *testing.T) {
		entry := statusPeer(t, http.StatusInternalServerError)
		d := testAggregator([]string{entry}, nil).overview(context.Background(), "", "", "", 60, now)
		if len(d.Rows) != 0 {
			t.Errorf("a 500 yielded rows: %+v", d.Rows)
		}
		if len(d.Notices) != 1 || !strings.Contains(d.Notices[0].Reason, "500") {
			t.Errorf("notices = %+v; want one mentioning 500", d.Notices)
		}
	})
}

// TestOverviewStateJSONCarriesMachines proves the poll response carries the
// machine list (so the page can refill the machine select without a reload) and
// that a self-reporting peer is absent from it, since it IS the local machine.
func TestOverviewStateJSONCarriesMachines(t *testing.T) {
	peer := wirePeer(t, rosterWire{Host: "studio", Rows: []wireRow{{SessionID: "P1", SourceApp: "a", Branch: "b", Status: statusWaiting}}})
	selfPeer := wirePeer(t, rosterWire{Host: dashboardTitle(), Rows: []wireRow{{SessionID: "DUP", SourceApp: "a", Branch: "b"}}})
	ag := testAggregator([]string{peer, selfPeer}, nil)

	r := httptest.NewRequest(http.MethodGet, "/api/overview", nil)
	r.RemoteAddr, r.Host = "127.0.0.1:9", "127.0.0.1"
	rec := httptest.NewRecorder()
	handleOverviewState(rec, r, ag)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d", rec.Code)
	}
	var resp struct {
		Machines []struct {
			Value string `json:"value"`
			Label string `json:"label"`
		} `json:"machines"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v\n%s", err, rec.Body.String())
	}
	keys := map[string]bool{}
	for _, m := range resp.Machines {
		keys[m.Value] = true
	}
	if !keys[dashboardTitle()] {
		t.Errorf("machines JSON missing the local machine: %+v", resp.Machines)
	}
	if !keys[peer] {
		t.Errorf("machines JSON missing the peer %q: %+v", peer, resp.Machines)
	}
	if keys[selfPeer] {
		t.Errorf("self-reporting peer leaked into the machines JSON: %+v", resp.Machines)
	}
}

// TestOverviewSelfSeenClearsWhenPeerStopsReportingSelf proves a peer hidden as a
// self-report reappears in the roster and dropdown once it answers with its own
// hostname — selfSeen must not stick until a restart.
func TestOverviewSelfSeenClearsWhenPeerStopsReportingSelf(t *testing.T) {
	now := time.Now()
	var asSelf atomic.Bool
	asSelf.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		host := "studio"
		if asSelf.Load() {
			host = dashboardTitle()
		}
		_ = json.NewEncoder(w).Encode(rosterWire{Host: host, Rows: []wireRow{{SessionID: "P1", SourceApp: "a", Branch: "b", Status: statusWaiting}}})
	}))
	t.Cleanup(srv.Close)
	entry := strings.TrimPrefix(srv.URL, "http://")
	ag := testAggregator([]string{entry}, nil)

	// First poll: it reports our hostname, so it is hidden (no rows, no dropdown entry).
	if d := ag.overview(context.Background(), "", "", "", 60, now); len(d.Rows) != 0 || len(d.Machines) != 1 {
		t.Fatalf("self-reporting peer not hidden: rows=%+v machines=%+v", d.Rows, d.Machines)
	}
	// It now reports its own hostname: selfSeen must clear, so it returns.
	asSelf.Store(false)
	d := ag.overview(context.Background(), "", "", "", 60, now)
	if len(d.Rows) != 1 || d.Rows[0].SessionID != "P1" {
		t.Fatalf("peer did not reappear after reporting its own host: %+v", d.Rows)
	}
	found := false
	for _, m := range d.Machines {
		found = found || m.Key == entry
	}
	if !found {
		t.Errorf("peer missing from the dropdown after selfSeen cleared: %+v", d.Machines)
	}
}

// TestOverviewMachineFilterOnSelfEntryShowsLocal proves ?machine=<a peer entry
// currently hidden as a self-report> does not blank the board: it is the local
// machine, so the local rows show. It also proves the same remap happens in the
// shell path and that the poll JSON carries the effective machine filter, so a
// reload's select agrees with the rows rather than falling to a blank "all".
func TestOverviewMachineFilterOnSelfEntryShowsLocal(t *testing.T) {
	now := time.Now()
	local := []Agent{{SessionID: "L1", SourceApp: "a", Branch: "b", Status: statusWorking}}
	selfPeer := wirePeer(t, rosterWire{Host: dashboardTitle(), Rows: []wireRow{{SessionID: "DUP", SourceApp: "a", Branch: "b"}}})
	ag := testAggregator([]string{selfPeer}, local)
	// Learn that selfPeer reports our hostname.
	if d := ag.overview(context.Background(), "", "", "", 60, now); len(d.Rows) != 1 {
		t.Fatalf("setup: want the local row only, got %+v", d.Rows)
	}
	d := ag.overview(context.Background(), selfPeer, "", "", 60, now)
	if len(d.Rows) != 1 || d.Rows[0].SessionID != "L1" {
		t.Errorf("?machine=<self entry> should show the local rows, got %+v", d.Rows)
	}
	// The shell path remaps identically, so a reload selects the local machine.
	if sh := ag.shell(selfPeer, "", "", 60); sh.FilterMachine != dashboardTitle() {
		t.Errorf("shell FilterMachine = %q; want the local hostname (remapped)", sh.FilterMachine)
	}
	// The poll JSON carries the effective (remapped) machine for the select.
	r := httptest.NewRequest(http.MethodGet, "/api/overview?machine="+selfPeer, nil)
	r.RemoteAddr, r.Host = "127.0.0.1:9", "127.0.0.1"
	rec := httptest.NewRecorder()
	handleOverviewState(rec, r, ag)
	var resp struct {
		Machine string `json:"machine"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v\n%s", err, rec.Body.String())
	}
	if resp.Machine != dashboardTitle() {
		t.Errorf("state JSON machine = %q; want the local hostname (remapped)", resp.Machine)
	}
}

// flipCase toggles each letter's case (a digits-only entry is unchanged).
func flipCase(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z':
			return r - 32
		case r >= 'A' && r <= 'Z':
			return r + 32
		}
		return r
	}, s)
}

// TestOverviewMachineFilterCanonicalises proves effectiveMachine canonicalises a
// ?machine= value against the current valid keys: a case-differing key resolves to
// its exact spelling, and an unknown name drops to "" (no filter, "all" shows every
// row) instead of blanking the board. shell() and the /api/overview JSON agree.
func TestOverviewMachineFilterCanonicalises(t *testing.T) {
	now := time.Now()
	local := []Agent{{SessionID: "L1", SourceApp: "a", Branch: "b", Status: statusWorking}}
	peer := wirePeer(t, rosterWire{Host: "studio", Rows: []wireRow{{SessionID: "P1", SourceApp: "a", Branch: "b", Status: statusWaiting}}})
	// A configured but unreachable peer whose entry carries letters, so flipping
	// its case is a real change. localhost resolves to loopback, so the fetch
	// fails fast (connection refused) and never touches the network.
	dead := deadPeer(t)
	deadEntry := "localhost" + dead[strings.LastIndex(dead, ":"):]
	ag := testAggregator([]string{peer, deadEntry}, local)
	self := dashboardTitle()

	mustFlip := func(s string) string {
		f := flipCase(s)
		if f == s {
			t.Fatalf("flipCase(%q) is a no-op; the case test is vacuous", s)
		}
		return f
	}

	cases := []struct {
		name          string
		machine       string
		wantEffective string
		wantRows      []string
	}{
		{"case-differing local hostname", mustFlip(self), self, []string{"L1"}},
		// An unreachable peer stays a valid filter: its exact spelling, no rows.
		{"case-differing unreachable peer", mustFlip(deadEntry), deadEntry, nil},
		{"unknown name shows all", "nope", "", []string{"L1", "P1"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := ag.overview(context.Background(), tc.machine, "", "", 60, now)
			got := make([]string, len(d.Rows))
			for i, a := range d.Rows {
				got[i] = a.SessionID
			}
			slices.Sort(got)
			if !slices.Equal(got, tc.wantRows) {
				t.Errorf("rows = %v; want %v", got, tc.wantRows)
			}
			if d.FilterMachine != tc.wantEffective {
				t.Errorf("FilterMachine = %q; want %q", d.FilterMachine, tc.wantEffective)
			}
			if sh := ag.shell(tc.machine, "", "", 60); sh.FilterMachine != tc.wantEffective {
				t.Errorf("shell FilterMachine = %q; want %q", sh.FilterMachine, tc.wantEffective)
			}
			r := httptest.NewRequest(http.MethodGet, "/api/overview?machine="+tc.machine, nil)
			r.RemoteAddr, r.Host = "127.0.0.1:9", "127.0.0.1"
			rec := httptest.NewRecorder()
			handleOverviewState(rec, r, ag)
			var resp struct {
				Machine string `json:"machine"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode: %v\n%s", err, rec.Body.String())
			}
			if resp.Machine != tc.wantEffective {
				t.Errorf("state JSON machine = %q; want %q", resp.Machine, tc.wantEffective)
			}
		})
	}
}

// TestOverviewLocalBuildFailureStillRendersPeers proves a failed local roster
// build becomes a notice for this machine while the peers' rows still render.
func TestOverviewLocalBuildFailureStillRendersPeers(t *testing.T) {
	now := time.Now()
	entry := wirePeer(t, rosterWire{Host: "studio", Rows: []wireRow{{SessionID: "P1", SourceApp: "a", Branch: "b", Status: statusWaiting}}})
	ag := newAggregator([]string{entry}, "127.0.0.1", nil, newFederateClient(), func(time.Time) ([]Agent, error) {
		return nil, errors.New("boom")
	})
	d := ag.overview(context.Background(), "", "", "", 60, now)

	if len(d.Rows) != 1 || d.Rows[0].SessionID != "P1" {
		t.Fatalf("peer rows should still render after a local build failure: %+v", d.Rows)
	}
	var local *peerNotice
	for i := range d.Notices {
		if d.Notices[i].Local {
			local = &d.Notices[i]
		}
	}
	if local == nil || local.Entry != dashboardTitle() {
		t.Fatalf("want a local-machine notice, got %+v", d.Notices)
	}
	if d.MachineCount != 1 {
		t.Errorf("MachineCount = %d; want 1 (the peer only; local did not build)", d.MachineCount)
	}
}

// --- HTML structure helpers --------------------------------------------------
// A deliberately small, overview-specific reader of the generated markup, so the
// structural tests above do not pin literal whitespace. It is not a general HTML
// parser; x/net/html is intentionally not a dependency.

func mustRenderOverview(t *testing.T, d overviewData) string {
	t.Helper()
	html, err := renderOverviewRoster(d)
	if err != nil {
		t.Fatalf("renderOverviewRoster: %v", err)
	}
	return html
}

type htmlCell struct {
	open  string // the opening <td …> tag, attributes included
	inner string // the markup between <td …> and </td>
}

var (
	tagStripRE = regexp.MustCompile(`(?s)<[^>]*>`)
	wsRE       = regexp.MustCompile(`\s+`)
)

// sliceBetween returns the substring between the first start and the next end.
func sliceBetween(s, start, end string) string {
	i := strings.Index(s, start)
	if i < 0 {
		return ""
	}
	s = s[i+len(start):]
	if j := strings.Index(s, end); j >= 0 {
		return s[:j]
	}
	return s
}

// bodyRows returns each <tr>…</tr> inside the first <tbody>.
func bodyRows(t *testing.T, html string) []string {
	t.Helper()
	body := sliceBetween(html, "<tbody>", "</tbody>")
	var rows []string
	for {
		i := strings.Index(body, "<tr")
		if i < 0 {
			break
		}
		j := strings.Index(body[i:], "</tr>")
		if j < 0 {
			break
		}
		rows = append(rows, body[i:i+j+len("</tr>")])
		body = body[i+j+len("</tr>"):]
	}
	return rows
}

// rowCells splits a <tr>…</tr> into its <td> cells (a td never nests another td).
func rowCells(row string) []htmlCell {
	var cells []htmlCell
	rest := row
	for {
		i := strings.Index(rest, "<td")
		if i < 0 {
			break
		}
		gt := strings.IndexByte(rest[i:], '>')
		if gt < 0 {
			break
		}
		openEnd := i + gt + 1
		end := strings.Index(rest[openEnd:], "</td>")
		if end < 0 {
			break
		}
		cells = append(cells, htmlCell{open: rest[i:openEnd], inner: rest[openEnd : openEnd+end]})
		rest = rest[openEnd+end+len("</td>"):]
	}
	return cells
}

// cellByLabel returns the inner markup of the row's cell with the given
// data-label, failing the test if there is none.
func cellByLabel(t *testing.T, row, label string) string {
	t.Helper()
	for _, c := range rowCells(row) {
		if attrVal(c.open, "data-label") == label {
			return c.inner
		}
	}
	t.Fatalf("no cell with data-label=%q in row:\n%s", label, row)
	return ""
}

// firstTag returns the opening tag (e.g. `<a href="…">`) of the first element of
// the given name in s, or "".
func firstTag(s, name string) string {
	return regexp.MustCompile(`(?s)<` + regexp.QuoteMeta(name) + `\b[^>]*>`).FindString(s)
}

// attrVal reads a double-quoted attribute's value out of a single tag string.
func attrVal(tag, name string) string {
	m := regexp.MustCompile(regexp.QuoteMeta(name) + `\s*=\s*"([^"]*)"`).FindStringSubmatch(tag)
	if m == nil {
		return ""
	}
	return m[1]
}

// countTag counts the opening tags of the given name in s (so <colgroup> does not
// count as a <col>).
func countTag(s, name string) int {
	return len(regexp.MustCompile(`<`+regexp.QuoteMeta(name)+`[\s/>]`).FindAllString(s, -1))
}

// textOf strips tags and collapses whitespace to the visible text of a fragment.
func textOf(fragment string) string {
	return strings.TrimSpace(wsRE.ReplaceAllString(tagStripRE.ReplaceAllString(fragment, " "), " "))
}

// stripTags removes every tag from s, leaving its text runs (each tag becomes a
// space so adjacent words do not merge).
func stripTags(s string) string {
	return tagStripRE.ReplaceAllString(s, " ")
}
