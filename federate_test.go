package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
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
	d := testAggregator([]string{entry}, local).overview("", "", "", 60, now)

	if len(d.Rows) != 2 {
		t.Fatalf("got %d rows, want 2: %+v", len(d.Rows), d.Rows)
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
	d := testAggregator([]string{entry}, local).overview("", "", "", 60, now)

	if len(d.Rows) != 1 || d.Rows[0].SessionID != "L1" {
		t.Fatalf("self-reporting peer leaked rows: %+v", d.Rows)
	}
	if len(d.Notices) != 0 {
		t.Errorf("self-reporting peer should be silent, got notices: %+v", d.Notices)
	}
}

func TestOverviewRefusedPeerNotice(t *testing.T) {
	now := time.Now()
	local := []Agent{{SessionID: "L1", SourceApp: "a", Branch: "b", Status: statusWorking}}
	entry := deadPeer(t)
	d := testAggregator([]string{entry}, local).overview("", "", "", 60, now)

	// The failed peer contributes no rows but the rest of the board still renders.
	if len(d.Rows) != 1 {
		t.Fatalf("got %d rows, want 1 (local only): %+v", len(d.Rows), d.Rows)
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
	if d := ag.overview("", "", "", 60, t0); len(d.Notices) != 0 {
		t.Fatalf("first poll should succeed, notices: %+v", d.Notices)
	}
	down.Store(true)
	d := ag.overview("", "", "", 60, t0.Add(5*time.Minute))
	if len(d.Notices) != 1 || d.Notices[0].LastSeen != "5m ago" {
		t.Fatalf("notice last-seen = %+v; want 5m ago", d.Notices)
	}
}

func TestOverviewPeerReasons(t *testing.T) {
	now := time.Now()
	e421 := statusPeer(t, http.StatusMisdirectedRequest)
	e404 := statusPeer(t, http.StatusNotFound)
	d := testAggregator([]string{e421, e404}, nil).overview("", "", "", 60, now)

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
	d := testAggregator([]string{entry}, nil).overview("", "", "", 60, now)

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
	d := testAggregator([]string{entry}, local).overview(entry, "", "", 60, now)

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

func TestOverviewPollRefusesForwarded(t *testing.T) {
	ag := testAggregator(nil, nil)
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
	if resp.Signature == "" {
		t.Error("empty signature")
	}
	// The overview is read-only: no CSRF token, no action markup, ever.
	if strings.Contains(resp.HTML, "csrf") || strings.Contains(resp.HTML, "/api/action") || strings.Contains(resp.HTML, "<form") {
		t.Errorf("overview html carries a write control:\n%s", resp.HTML)
	}
}

// TestOverviewContentRendersMachineChipsAndLinks renders the merged roster the
// poller swaps in and checks that rows from two machines land in one group, each
// tagged with its own machine chip and a link to that machine's board.
func TestOverviewContentRendersMachineChipsAndLinks(t *testing.T) {
	now := time.Now()
	local := []Agent{{SessionID: "L1", SourceApp: "clod", Branch: "fix-279", Status: statusWorking}}
	entry := wirePeer(t, rosterWire{Host: "studio", Rows: []wireRow{
		{SessionID: "P1", SourceApp: "clod", Branch: "fix-279", Status: statusWaiting},
	}})
	d := testAggregator([]string{entry}, local).overview("", "", "", 60, now)
	html := renderOverviewRoster(d)

	if html == "" {
		t.Fatal("overviewcontent rendered empty")
	}
	// Both machines' chips and board links appear.
	for _, want := range []string{
		`<span class="machinechip" title="studio">studio</span>`,
		`href="http://` + entry + `/"`,
		`href="/"`, // the local row links to this machine's own board
	} {
		if !strings.Contains(html, want) {
			t.Errorf("overview html missing %q:\n%s", want, html)
		}
	}
	// One cross-machine cluster: both rows carry the grouped accent.
	if n := strings.Count(html, `class="grouped`) + strings.Count(html, ` grouped"`) + strings.Count(html, ` grouped `); n < 2 {
		t.Errorf("want both rows grouped, got %d grouped markers:\n%s", n, html)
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
	d := testAggregator([]string{entry}, nil).overview("", "", "", 60, now)
	html := renderOverviewRoster(d)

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
	d := testAggregator([]string{entry}, nil).overview("", "", "", 60, now)
	html := renderOverviewRoster(d)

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
	for _, want := range []string{`href="/"`, `id="ck-filters"`, `id="ck-q"`} {
		if !strings.Contains(html, want) {
			t.Errorf("overview page missing read-only chrome %q", want)
		}
	}
	// data-action="…" is the write-button marker; the bare substring also appears
	// in a CSS selector in the shared styles, so match the quoted attribute form.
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

// A session-blocked overview row carries no BlockedOnSession, so its chip is a
// plain label: a blockjump button would be inert there (no jump handler).
func TestOverviewBlockedRowHasLabelNotJumpButton(t *testing.T) {
	local := []Agent{{SessionID: "L1", SourceApp: "a", Branch: "b", Status: statusBlocked, BlockedOn: "fix-1235"}}
	html := renderOverviewRoster(testAggregator(nil, local).overview("", "", "", 60, time.Now()))
	if !strings.Contains(html, "fix-1235") || strings.Contains(html, "blockjump") {
		t.Errorf("want the blocked-on label and no blockjump button:\n%s", html)
	}
}

var scriptSpanRE = regexp.MustCompile(`(?s)<script\b.*?</script>`)

// TestOverviewPageScriptsStayInsideScriptElements guards the type-to-filter code:
// it must be emitted inside a <script> element, never as visible body text. The
// substring tests above cannot tell the two apart.
func TestOverviewPageScriptsStayInsideScriptElements(t *testing.T) {
	ag := testAggregator(nil, []Agent{{SessionID: "L1", SourceApp: "clod", Branch: "b", Status: statusWorking}})
	r := httptest.NewRequest(http.MethodGet, "/overview", nil)
	r.RemoteAddr, r.Host = "127.0.0.1:9", "127.0.0.1"
	rec := httptest.NewRecorder()
	handleOverview(rec, r, ag)
	html := rec.Body.String()

	const marker = "function repairGroupStarts"
	if !strings.Contains(html, marker) {
		t.Fatalf("overview page lacks the type-to-filter code (%q) entirely", marker)
	}
	if rest := scriptSpanRE.ReplaceAllString(html, ""); strings.Contains(rest, marker) {
		t.Errorf("type-to-filter script rendered outside a <script> element (visible body text)")
	}
}

// TestOverviewRowShowsAppFirst proves each row carries its source_app in an app
// cell placed before the branch cell, as on /, with a matching header.
func TestOverviewRowShowsAppFirst(t *testing.T) {
	local := []Agent{{SessionID: "L1", SourceApp: "my-app-name", Branch: "fix-279", Status: statusWorking}}
	html := renderOverviewRoster(testAggregator(nil, local).overview("", "", "", 60, time.Now()))

	app := strings.Index(html, `<td data-label="app">my-app-name</td>`)
	if app < 0 {
		t.Fatalf("no app cell with the app name:\n%s", html)
	}
	if br := strings.Index(html, `class="branch`); br < 0 || br < app {
		t.Errorf("app cell should precede the branch cell (app=%d branch=%d)", app, br)
	}
	if !strings.Contains(html, "<thead>\n        <tr><th>app</th><th>branch</th>") {
		t.Errorf("header should list app before branch:\n%s", html)
	}
}
