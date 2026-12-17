# clodhopper

![clodhopper logo](https://www.olafalders.com/2026/06/29/on-hopping-claudes/clodhopper-logo.png)

A small, project-agnostic observability tool for Claude Code. It captures
lifecycle events from any project's hooks into a local SQLite database and
serves a read-only, per-host dashboard.

![The clodhopper dashboard](clodhopper.png)

Built as the "lightweight, inspiration-only" outcome of an evaluation of
[disler/claude-code-hooks-multi-agent-observability](https://github.com/disler/claude-code-hooks-multi-agent-observability):
same idea (see what your agents are doing across concurrent sessions), but on
the Go + SQLite stack, with secret scrubbing and bounded retention built in, and
no dependency on a running server for capture.

## Design in one breath

```
Claude Code hook (event JSON on stdin)
   -> clodhopper ingest --source-app NAME    # fast, scrubs secrets, writes one row
        -> ~/.claude/clodhopper/var/events.db (SQLite, WAL)

clodhopper serve    # run only when you want to look
   -> read-only dashboard on http://127.0.0.1:4555
```

Capture (write) and viewing (read) are decoupled through the shared SQLite file.
The dashboard being down never loses events; `ingest` never depends on a server.

## Quickstart

Up and running in about five minutes:

```bash
# 1. Install the binary (see Install for manual download / build-from-source).
ubi --project oalders/clodhopper --in ~/.local/bin

# 2. From a project's root, wire the capture hooks into its Claude Code settings.
cd /path/to/your/project
clodhopper init --project        # writes .claude/settings.json (idempotent)

# 3. Use Claude Code in that project as normal — events start flowing immediately.

# 4. When you want to look, start the dashboard:
clodhopper serve                 # http://127.0.0.1:4555
```

That's the whole loop: hooks capture in the background, and `serve` is a
read-only viewer you run on demand. The sections below cover install options,
the env-var config table, exactly what is (and isn't) captured, and wiring
details.

## Install

Prebuilt binaries for macOS, Linux, and Windows (amd64 + arm64) are attached to
every [release](https://github.com/oalders/clodhopper/releases/latest) — no
toolchain or C compiler required.

### With `ubi` (recommended)

[`ubi`](https://github.com/houseabsolute/ubi), the Universal Binary Installer,
picks the right release asset for your platform and installs it in one step:

```bash
ubi --project oalders/clodhopper --in ~/.local/bin   # any directory on your PATH
```

### Download a release manually

Grab the archive for your platform, extract the `clodhopper` binary, and drop it
anywhere on your `PATH`.

```bash
# Linux x86_64 — bump VERSION to the latest tag on the releases page
VERSION=0.0.6
curl -sSL "https://github.com/oalders/clodhopper/releases/download/v${VERSION}/clodhopper_${VERSION}_linux_amd64.tar.gz" \
  | tar -xz clodhopper
mv clodhopper ~/.local/bin/   # or any directory on your PATH
```

Archives follow `clodhopper_<version>_<os>_<arch>.{tar.gz,zip}`; verify a
download against the release's `checksums.txt`.

### Build from source

```bash
cd ~/.claude/clodhopper
go install ./...        # puts `clodhopper` on your PATH (GOBIN / $GOPATH/bin)
```

Building from source requires CGO (a C compiler) because it uses
`github.com/mattn/go-sqlite3`.

## Usage

```bash
clodhopper ingest --source-app myapp       # reads one hook event as JSON on stdin
clodhopper serve [--port 4555] [--host H | --tailscale] [--pane-peek [--pane-lines N]] [--enable-merge] [--peers H,...] # dashboard (read-only unless --enable-merge; default 127.0.0.1)
clodhopper prune [--days 14]              # delete events older than N days
clodhopper end --branch B                  # mark matching live sessions ended (teardown)
clodhopper block --branch B --on-branch C  # relax B's row until C's session leaves the board or C's PR merges/closes
clodhopper block --branch B --on-pr 123    # relax B's row until PR #123 in its repo merges or closes
clodhopper block --branch B --on-pane %7   # relax B's row while tmux pane %7 (any tmux target) runs a command
clodhopper unblock --branch B              # drop B's blocks
```

### Blocking one row on another

When one agent cannot move until another lands (say `fix-1234` waits for
`fix-1235` to merge), `clodhopper block --branch fix-1234 --on-branch fix-1235`
records that. Each side may be named with `--branch` / `--on-branch` or a
session-id prefix (`--session` / `--on-session`) and must resolve to exactly
one live session; an ambiguous match is refused with the candidates listed, as
are a self-block and a cycle. While the blocker is on the board and its PR is
not merged or closed, a blocked row that is **waiting** or **needs you** drops
to the background band as **blocked**; one that needs approval or input keeps
its status, since those are still yours to answer. Either way the row shows a
muted chip naming the blocker's branch (e.g. "fix-1235"); its label jumps to
the blocker's row. The block names the blocker *session*, so it lapses on its
own once that session leaves the roster (ended, or its pane gone) or its PR
merges or closes (a PR still in the merge queue keeps it), and a later session
on the same branch does not revive it. `clodhopper prune` sweeps blocks whose
sessions have no events left.

A row can also wait on a pull request with no session on the board:
`clodhopper block --branch fix-1234 --on-pr 123` blocks it on PR #123 of the
row's own GitHub repo (its worktree's `origin`), and is refused unless `gh`
confirms that PR is open. The chip reads "PR #123" and links to the PR. The
block lapses once `gh` reports the PR merged or closed; a failed lookup keeps
it, so without a working `gh` a PR block never lapses on its own — clear it with
`clodhopper unblock` or the chip's ✕. With `--enable-merge`, the row panel's
"blocked on" picker also offers the repo's open PRs (listed through `gh`,
refreshed every 5 minutes), minus the row's own.

A row can also wait on a command you started yourself in another tmux pane
(a long build, a test run): `clodhopper block --branch fix-1234 --on-pane
work:2.1` takes any tmux target and blocks the row while that pane runs a
command. The pane must be in the row's own tmux session, be no roster row's
pane, and be busy now: its terminal's foreground process group is not its
shell's (read with `ps`, so a script run by name counts too). The chip reads
"window 2 · make", or "same window · make" for a pane beside the row's own,
and has no jump. With `--enable-merge`, the picker's **panes** group offers
those busy panes, same window first. The block lapses, for good (though serve
keeps lapses only in memory, so a restart can revive one), once the pane
is back at its shell prompt, is gone from tmux's listing, or holds a different
process (tmux reuses pane ids); the row then alerts as **waiting for you**
again. Re-block to wait on a second command. If tmux or `ps` cannot be read,
the block holds. Limits: a pane running `ssh`, a nested shell or a REPL counts
as busy until that exits; a pane started with a command (`tmux new-window
make`) has no shell to return to, so it is never offered; and serve must share
the panes' pid namespace (a containerised serve reads no foreground group, so
nothing is offered and a stored block never lapses on its own).

An agent that knows the pane can instead watch it itself with a Monitor, and
the existing background tracking then shows its row as **waiting**. That is a
workaround, not a replacement: the agent rarely knows which pane, and watching
costs agent context for the whole run.

A row held by several blocks at once shows one chip (a session block first,
then a PR, then a pane) plus a "+N" hint whose tooltip names the others; the
chip's ✕ clears them all.

By default the dashboard binds `127.0.0.1` (loopback only). If your browser runs
on a different machine or namespace than the server (e.g. inside a container or
VM), bind all interfaces with `clodhopper serve --host 0.0.0.0` (or `CLODHOPPER_HOST=0.0.0.0`)
and reach it via that host's IP — note this exposes the dashboard to your LAN.
Add that IP or hostname to `CLODHOPPER_ALLOWED_HOSTS`: every route answers `421`
to a `Host` header other than loopback or the bind address, and `0.0.0.0` never
matches one.
A bind that resolves to a public IP is refused unless `CLODHOPPER_ALLOW_PUBLIC=1`
(or `--allow-public`) is set, since the dashboard has no auth or TLS.

To reach the dashboard from your other devices without exposing it to the LAN,
bind it to your [Tailscale](https://tailscale.com) IP instead of `0.0.0.0`:

```bash
clodhopper serve --tailscale
```

`--tailscale` resolves the host's IPv4 tailnet address (`tailscale ip -4`) and
binds it, equivalent to `clodhopper serve --host "$(tailscale ip -4)"`. It
cannot be combined with `--host`. Unlike the rest of clodhopper, the lookup is
not best-effort: if `tailscale` is missing or the node is down, `serve` exits
non-zero rather than silently bind elsewhere.

This listens only on the tailnet interface, so the dashboard is reachable from
any device on your tailnet (subject to your ACLs) but not from the local
network. Reach it at `http://<this-host's-tailscale-ip>:4555`, or by the host's
MagicDNS name once that name is listed in `CLODHOPPER_ALLOWED_HOSTS` (otherwise
it answers `421`).

### Federated overview

With several machines running clodhopper, `serve --peers mini-1,mini-2` (or
`CLODHOPPER_PEERS`; the flag wins) adds `/overview`: every machine's roster
merged into one board, each row tagged with its machine and linking to that
machine's own dashboard. Each entry is a host, or `host:port` for a peer on another port (the default
is 4555, whatever this server's own `--port` is); a malformed one is a usage
error. Without peers there is no `/overview` (404) and no link to it.

Routes:

- `/api/roster`: on every hopper, always. This machine's live rows as JSON,
  behind the Host allowlist only. It always answers as for a viewer who cannot
  run commands: no pane-foreground text, no block-picker lookups, no paths.
- `/overview` and `/api/overview` (its poll endpoint): only with peers, and
  only for loopback or Tailscale peers (`403` otherwise, and for a request with
  a forwarding header), whatever `--host` binds to.

Deployment:

- Bind each peer to its Tailscale address (`--tailscale`).
- Each peer must accept the name the aggregator uses for it: that name is the
  `Host` header it sends, so list it in the peer's `CLODHOPPER_ALLOWED_HOSTS`
  (the bind address is always accepted).
- The entry must also be a name your browser can reach, because each row's link
  is built from it.
- Listing the aggregator itself in the peer list is harmless: a peer reporting
  the aggregator's own hostname is skipped, so one shared `CLODHOPPER_PEERS`
  works on every machine.

The overview is read-only: the aggregator only ever sends `GET /api/roster` to a
peer and proxies no action, so act from the machine's own dashboard. It does not
merge the activity tallies or events table, and it has no separate merge-queue
section: a row whose PR is in a machine's merge queue appears inline among that
machine's rows, carrying its queue-position pill.

A peer that does not answer is named above the roster, with when it last
answered, and contributes no rows that round:

- `no answer`: refused, timed out, or unreachable. Connecting gives up after 2s
  and the whole request after 15s, since a busy peer can take 8-12s to build its
  board.
- `HTTP 421`: the peer does not allow the name the aggregator used; add it to
  that peer's `CLODHOPPER_ALLOWED_HOSTS`.
- `HTTP 404`: the peer is too old to serve `/api/roster`; upgrade it.

The page loads at once and fills in on its first poll. It then refreshes every
60s (the **auto-refresh** dropdown changes that; `CLODHOPPER_REFRESH_SECS` does
not apply here), and pauses while the tab is hidden.

### Peeking at a live pane

- `--pane-peek` (default off): enable the **live tmux pane peek**. When set, each
  roster row whose Claude tmux pane is still alive shows a ⤢ control that expands
  the pane's last lines inline, fetched live from `tmux capture-pane`. Nothing is
  stored — the pane text exists only in the HTTP response.
- `--pane-lines` (default 40, range 1–2000): how many trailing lines a peek shows.

> **Exposure:** the peek streams **live terminal content** (your Claude
> conversation, code, and anything else on that pane, including pasted secrets) to
> whoever can reach the dashboard. It is redacted only best-effort by the same
> secret-shaped-substring scrubber used elsewhere — a denylist that can miss
> things — so it is **off by default** and should be enabled only where the
> dashboard itself is on a trusted network (e.g. bound to your Tailscale IP via
> `--tailscale`). The trust boundary is your tailnet, not the scrubber.

Worth knowing before you bind beyond loopback: the roster's branch cell shows
each session's absolute worktree path on hover and copies it on click, so
anyone who can load the dashboard can read your directory layout — which
usually means your OS username and your project or client names. That is the
point of the affordance (it is how you get to the agent), and the board has no
auth either way, but it is a little more than the branch and app names the
board used to expose.

Beside the branch, a tag icon copies each live session's Claude session name
(the peer name other sessions message it by); hover it to see the name. The
name is read live from `~/.claude/sessions` and never stored. Phones don't show
the icon. Where a name is
known it replaces the short session id in the id columns.

### Merging PRs from the dashboard

- `--enable-merge` (default off): turn on the roster's **PR-action buttons**.
  When set, each roster row gains squash / squash + admin / close / ready
  buttons, plus the **session actions** (including **rebase**) and an **end**
  button that just dismisses the row. The destructive ones (**monitor ci**,
  **rebase**, **end**, and the PR **run**) sit behind a two-step confirm;
  **+ watcher** and **reload plugins** fire on one click. **ready** runs
  `gh pr ready` in that row's worktree. **squash** and **close** start your local
  `merge-pr` in a new `merge-pr` window of the row's own tmux session and return
  at once, so a merge queue can take as long as it needs: merge-pr merges or
  closes the real PR, removes the worktree, and kills that tmux session, same
  as if you'd typed the command yourself, and the row drops once the dashboard
  sees its pane gone. As with any session ended outside the dashboard, the
  dead-pane check keeps rows while no row matches a live pane, so a lone row
  may need **end**. **squash** and **close** need the row to be in a live tmux
  pane. If merge-pr fails, its window stays open showing the error.
  `--squash --admin` bypasses branch protection using your own `gh`
  authentication.

  Whatever address the server is bound to, every action that runs a command
  (the PR actions and the session actions) is accepted only from a
  **loopback or Tailscale peer** — `127.0.0.0/8`, `::1`, `100.64.0.0/10`, or
  `fd7a:115c:a1e0::/48`. A LAN peer reaching a `--host 0.0.0.0` dashboard (by an
  allowed `Host`) gets the read-only board and a `403` for anything else: no
  action buttons are rendered for it, and the CSRF token is not emitted into its
  page either, so even the exec-free **end** action is out of reach. The peer
  address is taken from the connection only — forwarding headers such as
  `X-Forwarded-For` are never consulted — and there is no override flag.

  A request that *carries* a forwarding header (`X-Forwarded-For`, `X-Real-IP`,
  `Forwarded`, `X-Forwarded-Host`) is refused outright, whether or not it would
  run a command: behind a proxy the peer cannot be attributed at all, so even the
  exec-free **end** is refused. A `Host` header that does not name this dashboard
  is refused too (the DNS-rebinding defence).

  The same gate — proxy refusal, `Host` allowlist, peer network — covers
  `--pane-peek`'s `/api/pane`, which execs `tmux` and streams a live pane's text.

  > **Do not run `serve --enable-merge` behind a reverse proxy, `tailscale
  > serve`, nginx/Caddy, a container port forward, or `ssh -L`.** The peer gate
  > assumes a direct socket: through a proxy every request arrives from
  > `127.0.0.1` and *any* peer that can reach the proxy passes it. A request
  > carrying a forwarding header is refused for that reason, but a proxy that
  > strips those headers — and `ssh -L`, which never adds one — is invisible to
  > us. Bind the dashboard directly instead (loopback, or `--tailscale`).

  > **`--host 0.0.0.0` on a CGNAT uplink weakens the gate.** `100.64.0.0/10` is
  > the carrier-grade NAT range generally, not Tailscale's private property:
  > mobile hotspots, Starlink, some WISPs and consumer routers hand out
  > addresses in it, and a neighbouring device that lands in that range passes
  > the peer check. Binding the tailnet address directly (`--tailscale`)
  > sidesteps this — nothing off the tailnet can then even connect.

The PR-action form on each row is a three-way radio (squash / close / ready)
plus two modifiers and a single **run** button:

- **squash** runs `merge-pr --squash`; **close** runs `merge-pr --close`;
  **ready** runs `gh pr ready` (non-destructive — the session keeps running).
- **`--admin`** (squash only) adds `--admin`, bypassing branch protection with
  your `gh` auth. **`--force`** (squash only) adds `--force`, merging even with
  uncommitted changes in the worktree. Both grey out unless squash is selected.
- The exact command it will run is shown inline, and **run** is a two-step
  confirm: the first click states the consequence, the second fires it — so a
  stray click can never trigger a merge or close.

When a row's Claude session is in a live tmux pane, it also gains four **session
actions** that drive that pane directly (they do not touch a PR):

- **monitor ci** sends `/clear` then `/monitor-ci` into the agent's own pane.
  This is **destructive**: `/clear` drops the agent's current context. The two
  are sent as separate keystroke batches with a short pause in between, because
  `/clear` makes the agent's TUI redraw its input line and keys arriving during
  that redraw are swallowed (notably in sandboxed sessions).
- **+ watcher** is additive: it opens a **new** pane in the existing tmux
  session running `nn claude`, then sends `/monitor-ci` to it, leaving the
  original agent untouched.
- **reload plugins** sends `/reload-plugins` into the agent's own pane. It is
  refused for a row blocked on a permission prompt or question, since the Enter
  would answer the prompt.
- **rebase** sends `/kitchen-sink:git-rebase` into the agent's own pane, asking
  the agent to rebase onto the default branch, resolve any conflicts, and
  force-push. **This rewrites the branch's history.** There is no `/clear`
  first: the agent's existing context helps it resolve conflicts. Clicked
  while the agent is working, it queues behind the current turn and runs when
  that finishes. Like **reload plugins**, it is refused for a prompt-blocked row.

A **reload plugins (all)** button above the roster sends `/reload-plugins` to
every session at once and reports, per row, what it sent or skipped and why,
with errors and skips listed first and highlighted. Each row names the session
by project, branch and short id, plus the directory it was launched from.
The targets are re-derived server-side: rows not in tmux are listed for a manual
reload, rows sharing a pane are sent to once (via the newest session), working
rows are skipped unless **include working** is ticked, and a row blocked on a
permission prompt or question is **never** sent to (the Enter would answer it).
Once a run finishes, a **clear report** button dismisses its report.

A **restart (all)** button beside it exits and resumes every eligible session
(for example to pick up a new Claude Code build), reporting per row the same
way. Because `/exit` kills the process, it uses the two-step confirm and is
stricter than reload: only **idle** and **waiting for you** rows are restarted;
working rows, rows waiting on background work, subagents or shells (they would be
killed), and prompt-blocked rows are skipped, with no override. For each target
it sends `/exit`, waits (up to ~15s, plus a few seconds if nono's review must be
cancelled) for the pane to be back at a shell (`bash`,
`zsh`, `fish` or `sh`) — if `nono`'s exit-time denied-paths review is the last
thing on screen instead, it sends a fixed Escape key to cancel that and waits
again — then checks that shell is in the directory the session was launched
from, then types `nn --resume <session id>` — never `--continue`
or `--fork-session`. A pane that never reaches a shell, or whose shell is
somewhere else, is reported as an error and nothing more is typed into it, and a
pane already at a shell (a stale row) gets nothing at all (no
`cd` is ever sent); a resume that has not left the shell after a few seconds is
reported as "exited but did not resume". Only UUID session ids are restarted,
and each run writes one audit line to serve's stderr.

Every row — pane or no pane — also gains an **end** button in its session group. It is the dashboard
equivalent of `clodhopper end --session <id>`: it writes the synthetic
`SessionEnd` that drops the row from the roster, and does nothing else. No
process is killed and no repo is touched, so it is the way to clear a stale row
left behind by a hard-killed agent. The row comes back if that session ever
emits another event.

The row panel's **blocked on** picker and **mark blocked** button do what
`clodhopper block` does: they mark *this* row as waiting on the row, PR or pane you pick,
not the other way round. The blocked-on chip gains an **✕** that unblocks.
A row blocked on a session is listed indented under that session's row, when
that row is shown.
Like **end**, these only write clodhopper's own database (a PR or pane block
first reads `gh`, or tmux and `ps`, to check its target, so like the session
actions it needs a loopback or Tailscale peer).

A row that leaves the merge-queue section stays there with its PR's outcome:
**merged** (with when) or **closed**, muted; **left queue**, as an alert, if
the PR is still open but out of the queue; or **gone — state unknown**. A row
that needs you goes back to the roster instead. Once its session is gone the
state comes from `gh pr view N --repo OWNER/REPO` plus the merge-queue lookup,
so a PR still waiting its turn shows **still queued · session gone**. Its
**dismiss** button drops the row from the merge-queue table (a live session
returns to the roster). Dismiss touches nothing else. A merged or closed row whose
pane is still live (so it needs `--pane-peek`) also offers **tear down**, which
runs `merge-pr --punt` in a new window of the row's tmux session: it removes the
worktree, local branch and tmux session and leaves the PR alone. The server
re-checks that the row's own PR is merged or closed first. These rows live in serve's memory only (24h,
at most 100), so a restart clears them.

> **Exposure:** this is a **write** capability, not just a read one. It is
> gated behind CSRF (a custom header token, checked in constant time), a
> Host-header allowlist (`CLODHOPPER_ALLOWED_HOSTS`) that defends against DNS
> rebinding, and a closed argv allowlist — no free-form string from the
> request ever reaches a command line. None of that changes who it acts as: it
> runs with **your** credentials against **your** repos. The session actions
> additionally send **keystrokes into live tmux panes**. (**end**, **block** and
> **unblock** are the mild ones: they only write clodhopper's own database;
> **dismiss** writes nothing to the database.) Everything here is
> gated behind `--enable-merge` **and** restricted to loopback/Tailscale
> peers, so enable it only on a **trusted, single-operator network**
> (loopback, or your tailnet via `--tailscale`), never on a public bind.

### The debug view

By default the dashboard shows only the **roster** — the "which agent needs me"
board. The **Activity** and **Recent events** sections are diagnostics, hidden
unless you opt in: click **debug** in the header (or add `?debug=1` to the URL).
The choice persists across reloads and rides along with the other query params
(filters, refresh, roster window).

The roster heading counts its rows plus merge-queue rows whose session is still on
the roster with a live tmux pane (one that has left the roster no longer counts,
even if its pane is still live), and its corner shows their process trees' total
memory, best-effort: PSS on Linux, falling back to per-process RSS (so a figure
may mix both), RSS elsewhere.
The total repaints only when it crosses a 256 MiB step, so a small change can lag.
The debug view adds a per-agent `mem` column.

### Which model each agent runs

Each roster and merge-queue row shows its main agent's model as a small chip
after the session name ("Fable 5.2"; the tooltip has the full model id), and the
roster heading tallies them ("2 Fable 5.2 · 1 Opus 5.5 · 3 Haiku 5.5 · 1
unknown"), most expensive first, so a glance says how many costly agents are
running. Fable and Mythos get one tint, Opus another, and everything else stays
muted. The tally covers the same rows as the agent count and adds up to it. A
phone has no session column, so it shows the tally only.

The model comes from the session's `SessionStart` hook and is updated by
`PostModelSwitch` (`/model`, an automatic fallback, a restore on resume). Claude
Code does not always report it: `claude -p` sessions never do, and a session may
start without one after `/clear` or a recovery. Those rows get no chip and count
as **unknown**; they are never guessed, and never left out. Subagent models are
not shown, and the chip names a model, not what the session has spent.

Installs wired before this feature lack the `PostModelSwitch` hook: re-run
`clodhopper init` to add it. Sessions already running show a model only after
they next start or switch.

### Filtering the board

The **filters** strip's `source_app` and `branch` dropdowns narrow the roster,
the merge queue and the activity tallies (the `branch` list holds the live
roster's branches); its `event_type` box appears only in the debug view, since
only Recent events reads it. For a quick look, the box above the roster hides
every roster and merge-queue row whose text (badge labels and the worktree path
included) lacks what you type, case-insensitively. `/` focuses it; `Esc` or the
`×` button clears the term (`Esc` on an empty box keeps focus there and still
closes an open peek). The term rides in the URL as `#q=…`, so a reload or
bookmark keeps it. While the merge queue is folded, its header shows how many
of its rows match.

`ingest` is what hooks call. It is designed to **never** break a tool call: any
error (bad JSON, unwritable DB, …) results in exit 0, and diagnostics are
written to stderr only when `CLODHOPPER_DEBUG` is set.

### Timestamps in the transcript

`ingest` also prints a small hook response that makes Claude Code show the local
time (24-hour `15:04:05`) in the session transcript, so a glance tells you when
an agent finished or started waiting:

| Hook | What you see |
|---|---|
| `Stop` | `Finished 15:04:05` |
| `Notification` | the notification text, then ` — 15:04:05` (`Waiting — 15:04:05` if it has none) |
| `MessageDisplay` | each assistant message prefixed with `[15:04:05] ` |
| `UserPromptSubmit` | nothing visible; with `CLODHOPPER_STAMP_CONTEXT=1` the model is told `Message sent at local time 15:04:05 EDT` |

The stamp is printed before anything touches the database, so an unwritable DB
or a slow `git` never costs you one. `MessageDisplay` fires for every streamed
chunk and carries the message text, so it is never recorded — it only stamps.
`CLODHOPPER_STAMPS=0` turns every stamp off; `CLODHOPPER_DISABLED=1` stops
capture but leaves the stamps on. The time zone is the hook process's local
zone (`TZ` is honoured).

Installs wired before this feature lack the `MessageDisplay` hook: re-run
`clodhopper init` (it only adds what is missing) to get the message prefix.
`MessageDisplay` needs a Claude Code version that emits it; older versions simply
never fire it.

Known limitation: a turn you interrupt (Esc) fires no `Stop` hook, so it gets no
`Finished` stamp.

### Tearing down agents from scripts

The roster treats a session as gone when it sees a `SessionEnd` event. A hard
kill — `tmux kill-session`, `kill -9`, a crash, or laptop sleep — gives Claude
Code no chance to emit `SessionEnd`, so the agent would otherwise linger as a
"waiting for you" zombie until the retention cap expires. The dashboard hides a
row whose recorded tmux pane no longer exists (or now belongs to another tmux
session), so a closed pane or restarted tmux server clears itself. A row whose
pane is back at a shell (`bash`, `zsh`, `fish` or `sh`) in the directory the
session was launched from is hidden too, so a crashed Claude clears itself, and
so is one whose pane has since started another Claude session (a headless
`claude -p` the agent itself launched there does not count). The
check runs whether or not `--pane-peek` is on (serve lists tmux panes, cached
~5s), and an unreachable tmux hides nothing. A session outside tmux, or one
killed while its pane is still running something else, still needs an explicit
end.
If a script tears down sessions that way, have it tell clodhopper first:

```bash
clodhopper end --branch "$branch"
```

This writes a synthetic `SessionEnd` for every live session on that branch. The
script never needs Claude's `session_id` — clodhopper resolves the branch (or
`--cwd`) to the live sessions itself. To reap one session by hand, pass
`--session` the id fragment the roster shows; it matches by prefix and refuses
(listing the candidates) if the fragment is ambiguous. Guard the call so it
no-ops where the binary is absent:

```bash
command -v clodhopper >/dev/null && clodhopper end --branch "$branch"
```

Switching the kill to a gentler signal is not a reliable alternative — Claude
Code only sometimes fires `SessionEnd` on `SIGTERM`/`SIGINT`, and a closing
pane's `SIGHUP` usually kills it before cleanup runs.

## Configuration (environment)

| Var | Default | Meaning |
|---|---|---|
| `CLODHOPPER_DB` | `~/.claude/clodhopper/var/events.db` | SQLite path. |
| `CLODHOPPER_RETAIN_DAYS` | `14` | Events older than this are pruned (opportunistically on ~1% of ingests, and on demand via `prune`). |
| `CLODHOPPER_DISABLED` | unset | `1` stops `ingest` capturing events. Transcript stamps still print (see `CLODHOPPER_STAMPS`). |
| `CLODHOPPER_STAMPS` | on | `0` turns off the finished/waiting/message timestamps `ingest` prints into the transcript. |
| `CLODHOPPER_STAMP_CONTEXT` | unset | `1` also tells the model the local time each prompt was sent (adds a line of context per prompt). |
| `CLODHOPPER_PORT` | `4555` | Dashboard port. |
| `CLODHOPPER_HOST` | `127.0.0.1` | Dashboard bind address. Set `0.0.0.0` for container/LAN access. |
| `CLODHOPPER_ALLOW_PUBLIC` | unset | Set to `1` to allow `serve` to bind a public IP (refused by default; the dashboard has no auth or TLS). Also settable per-run with `--allow-public`. |
| `CLODHOPPER_ALLOWED_HOSTS` | unset | Comma-separated extra `Host:` header values accepted on every route, beyond loopback and the bind host, which are always allowed; any other `Host` gets `421` (the DNS-rebinding defence). Add any other name you browse to: a Tailscale MagicDNS name, or the LAN IP or hostname used to reach a `--host 0.0.0.0` bind, since a wildcard bind address never matches a `Host` header. It widens the accepted `Host:` header, NOT the accepted peer: actions that run commands still require a loopback or Tailscale peer address. |
| `CLODHOPPER_PEERS` | unset | Comma-separated `host` or `host:port` (default port 4555) of other hoppers whose rosters `serve` merges into `/overview` (see Federated overview); `--peers` overrides it. Empty leaves the overview off. |
| `CLODHOPPER_WAITING_RETAIN_HOURS` | `720` (30 days) | How long a session with no `SessionEnd` stays on the roster. The default is generous on purpose so a long-idle but still-alive agent (overnight, a weekend, a multi-day pause) stays visible. In practice this window is also bounded by `CLODHOPPER_RETAIN_DAYS` (default 14): pruned events leave the roster regardless, so raise both to keep a session visible beyond two weeks. Reap finished or hard-killed sessions explicitly with `clodhopper end` rather than relying on this timeout. The dashboard's **roster window** dropdown narrows the board per-view (e.g. to the last day) without changing this configured cap. |
| `CLODHOPPER_STALE_SHELL` | `2h` | A Go duration. A row waiting on a background shell that has run this long, with its main agent silent as long, escalates from "waiting on 1 shell" to an alert, `1 shell · 19h · stuck?`, whose tooltip names the shell's command (e.g. a `gh pr checks --watch` on a check that never finishes). The shell is still counted, never dropped. A shell owned by a still-active subagent never escalates: that subagent is watching it. `0` disables. |
| `CLODHOPPER_DEBUG` | unset | If set, `ingest` writes errors to stderr. |

## What gets captured (and what does not)

Each event row holds: timestamp, `source_app`, `cwd`, `session_id`,
`event_type`, `tool_name`, a short human `summary`, and the full **scrubbed**
event JSON.
It also records a `launcher` label (`nono` when `$NONO_CAP_FILE` is set, else
`claude`), shown as 🔒 / 🤖 in its own roster column; no environment value is stored.

Privacy guarantees:

- **No transcript / chat capture.** The hook's `transcript_path` file is never
  read. `prompt` fields are truncated to an 80-character preview.
- **Secret scrubbing before persistence**, in three layers:
  1. JSON string values under credential-shaped keys (`*token*`, `*secret*`,
     `*password*`, `*api_key*`, `*_key`, …) are redacted wholesale.
  2. Secret-shaped substrings anywhere are redacted: `NAME=value` /
     `NAME: value` credential assignments, `Authorization: Bearer/Basic …`,
     AWS access key IDs, GitHub tokens (`ghp_…`, `github_pat_…`), and PEM
     private-key blocks.
  3. The `summary` line is built from a per-tool allowlist (Bash → command,
     Read/Edit/Write → file path only) and is itself scrubbed.

Redactions appear as `«redacted»`.

## Wiring a project

The easiest way is `clodhopper init`, run from the project's root. It writes the
ingest hooks for every Claude Code lifecycle event into the project's settings,
idempotently (safe to re-run):

```bash
clodhopper init --project                 # -> .claude/settings.json (committed)
clodhopper init --local                   # -> .claude/settings.local.json (gitignored)
clodhopper init --project --dry-run       # preview without writing
```

With neither `--project` nor `--local` it prompts you to choose. `--source-app`
defaults to the git repo name (the *main* repo's name even from a linked
worktree, so it stays distinct from the branch); pass `--source-app NAME` to
override (required outside a git repo). The generated command is guarded so
environments without the binary simply no-op; `--guard command` (default) uses
the portable
`command -v clodhopper` check, `--guard is` uses the `is there clodhopper` helper.

`init` writes 2-space-indented JSON; the first run on an existing committed
settings file will re-sort its keys (a one-time noisy diff) — preview with
`--dry-run`.

Or, by hand: add hooks to the project's `.claude/settings.json` (or
`settings.local.json`). Guard on the binary existing so environments without
`clodhopper` simply no-op:

```json
{
  "hooks": {
    "PreToolUse": [
      { "hooks": [ { "type": "command",
        "command": "command -v clodhopper >/dev/null 2>&1 && clodhopper ingest --source-app myproject || true" } ] }
    ]
  }
}
```

`source_app` is a static label per project; finer grouping (worktree, session)
comes from the `cwd` / `session_id` already in each hook payload.

## Development

```bash
go test ./...   # requires CGO
go vet ./...
```

Runtime data lives under `var/` (gitignored).

### Testing

```bash
cd e2e && npm ci && npx playwright test   # rendered-page layout + behavior tests
```

The Playwright suite in `e2e/` builds `clodhopper` from the working tree, seeds a
throwaway database with worst-case fixtures (`e2e_seed_test.go`, build tag
`e2eseed`, so plain `go test ./...` skips it), and serves it on
`127.0.0.1:9324` with no write path and no host `CLODHOPPER_*` config. Every
server the config starts goes through `e2e/serve.sh`, which puts stub `tmux`,
`ps`, `gh` and `git` on `PATH` (the `tmux` only lists the seeded panes and fails
everything else), so no real tmux is ever reached. The suite checks that status
badges and time cells are never clipped and the page never scrolls sideways at
1440, 641 and 390px wide, plus the theme toggle, filter strip, type-to-filter box
and refresh CI button.
`overview.spec.ts` runs against its own server on `127.0.0.1:9326`: an
aggregator with `--peers` pointed at `127.0.0.1:9327`, where `peer-proxy.cjs`
relabels another seeded `serve` (itself on `127.0.0.1:9328`) under another
hostname, so the merged board shows two distinct machines from one working tree.
`restart.spec.ts`, `swap.spec.ts`, `merge.spec.ts`, `session.spec.ts`,
`block.spec.ts`, `ledger.spec.ts` and `filter-panels.spec.ts` run against a
separate server on `127.0.0.1:9325` started with `--enable-merge --pane-peek`,
covering the restart (all) arm/confirm, Escape and report table,
what a poll's repaint carries over (open peeks and their scroll, open actions
panels, focus, and the hold-off while an action is busy), a squash's result
line, and how the type-to-filter box treats open panels. That server is
just as isolated: `restart.spec.ts` and `merge.spec.ts` answer `/api/action`
with canned results, `swap.spec.ts` and `filter-panels.spec.ts` stub
`/api/pane`, and any exec request a test didn't stub is aborted and fails the
test, so nothing reaches the real write path. JetBrains
Mono comes from `@fontsource/jetbrains-mono`, so the measurements match on
every machine. CI runs it as the blocking `e2e` job and uploads the HTML
report on failure.

Locally the suite uses the browsers already in `PLAYWRIGHT_BROWSERS_PATH` (the
shared host bundle in `~/.cache/ms-playwright`); don't run `playwright install`
there. `@playwright/test` is pinned to exactly 1.64.1, which needs chromium
revision 1248 in that bundle. Before bumping the pin, refresh the host bundle
with `installer/playwright-mcp.sh` (it lives in the user's installer setup,
outside this repo), run outside the sandbox.

### Linting and formatting

Linting is orchestrated by [precious](https://github.com/houseabsolute/precious),
which drives `gofmt`, `go vet`, and `golangci-lint` from one config
(`precious.toml`). The same checks run in the pre-commit hook and in CI, so a
formatting or lint slip fails the commit instead of the build.

Install the tools (any method works — they're plain release binaries). CI uses
[`ubi`](https://github.com/houseabsolute/ubi), which fetches prebuilt binaries
with no compile step:

```bash
# Bootstrap ubi itself (one time), if you don't already have it:
curl --silent --location \
  https://raw.githubusercontent.com/houseabsolute/ubi/master/bootstrap/bootstrap-ubi.sh \
  | TARGET=~/.local/bin sh

# Then the lint tools:
ubi --project houseabsolute/precious --in ~/.local/bin
ubi --project golangci/golangci-lint --tag v2.12.2 --in ~/.local/bin
```

Then:

```bash
precious lint --all    # check everything (what CI runs)
precious tidy --all    # auto-fix formatting in place
precious lint -s       # check only staged files (what the hook runs)
precious tidy -s       # auto-fix only staged files (hook failure suggests this)
```

Enable the pre-commit hook once per clone:

```bash
scripts/pre-commit --init
```

The hook runs `precious lint -s` on staged files and blocks direct commits to
`main`. If `precious` isn't on `PATH` it no-ops rather than blocking, so a clone
without it still works.
