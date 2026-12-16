#!/bin/sh
# Playwright's webServer: build clodhopper from this working tree, seed a
# throwaway DB with the worst-case fixtures, and serve it locked down — no real
# DB, no real tmux, no host CLODHOPPER_* config, and no write path unless the
# second argument is --enable-merge, which also turns on --pane-peek (the
# restart, swap, merge, session and block specs, which stub every /api/action
# and /api/pane). --peers HOST:PORT instead makes it an aggregator over that
# peer, still loopback-only (overview.spec.ts).
#
# usage: serve.sh PORT [--enable-merge | --peers HOST:PORT]
set -eu

case "${2-}" in
'' | --enable-merge) ;;
--peers) [ -n "${3-}" ] || exit 2 ;;
*)
	echo "usage: serve.sh PORT [--enable-merge | --peers HOST:PORT]" >&2
	exit 2
	;;
esac

repo=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d "${TMPDIR:-/tmp}/clodhopper-e2e.XXXXXX")
trap 'rm -rf "$tmp"' EXIT
# A signal must exit via the EXIT trap too (Playwright stops us with SIGTERM).
trap 'exit 143' TERM INT

# shellcheck disable=SC2046 # word-splitting the variable names is the point
unset TMUX TMUX_PANE $(env | sed -n 's/^\(CLODHOPPER_[A-Z_]*\)=.*/\1/p')
export CLODHOPPER_DB="$tmp/events.db"
# Unsetting TMUX doesn't stop a tmux call reaching the host's default server
# socket, so a stub tmux shadows the real one: it lists the seeded panes (so
# their peek controls render) and fails everything else, should an action ever
# slip past the tests' stubs. TMUX_TMPDIR backs that up if the stub is bypassed.
export TMUX_TMPDIR="$tmp"
mkdir "$tmp/bin"
cat >"$tmp/bin/tmux" <<'STUB'
#!/bin/sh
# Every seeded pane id (e2e_seed_test.go) must be listed, or dropDeadPanes hides its row; %9004 is the landing fixture's.
# Pane pid 0 so serve reads no host process's memory; %9006 is the pane-blocked row's.
[ "${1-}" = list-panes ] || exit 1
printf '%s\t0\t$1\t@1\t1\tseeded\tclaude\tmain\t/nonexistent\n' %9001 %9002 %9004 %9006
# Longer than the merge-queue session column's old 18ch, so merge.spec.ts can catch it clipping.
printf '%%9003\t0\t$2\t@9\t1\tseeded-merge-queue-session-name\tclaude\tmain\t/nonexistent\n'
# A busy non-roster pane in window 2 of "seeded", for block.spec.ts; its pid is above Linux's pid_max, so it names no host process.
printf '%%9005\t4194305\t$1\t@2\t2\tseeded\tnpm\tbuild\t/nonexistent\n'
STUB
chmod +x "$tmp/bin/tmux"
# A stub ps answers serve's pane foreground read (%9005 runs a job; the pid-0
# panes are never asked about) and hands every other call to the host's ps.
real_ps=$(command -v ps)
cat >"$tmp/bin/ps" <<STUB
#!/bin/sh
if [ "\${1-} \${2-}" = "-o pid=,tpgid=" ]; then echo '4194305 4194399'; exit 0; fi
exec "$real_ps" "\$@"
STUB
chmod +x "$tmp/bin/ps"
# A stub gh puts two seeded merge-queue rows (e2e_seed_test.go) in the queue,
# ejects one, reports the merged row's PR merged and the draft-conflict row's a
# conflicted draft, keyed on the row's cwd (the queue reply on the PR id that
# cwd's pr view gave); every other cwd has no PR. The exec
# server also gets a "landing" row, queued on its first lookup (serve's first
# render) and merged after, for ledger.spec.ts.
# Single-shot: landing.seen never resets and ledger.spec.ts dismisses the row, so that spec cannot retry.
export CLODHOPPER_E2E_REPOS="$tmp/repos"
mkdir -p "$CLODHOPPER_E2E_REPOS/queued" "$CLODHOPPER_E2E_REPOS/ejected" "$CLODHOPPER_E2E_REPOS/merged" "$CLODHOPPER_E2E_REPOS/queued-approval" "$CLODHOPPER_E2E_REPOS/draft-conflict"
# Only merge mode seeds the ledger's landing row; --peers must not (it has no ledger).
[ "${2-}" != --enable-merge ] || mkdir "$CLODHOPPER_E2E_REPOS/landing"
cat >"$tmp/bin/gh" <<'STUB'
#!/bin/sh
# serve lists open PRs by --repo=, not from a worktree: draft-conflict's repo has two (block.spec.ts).
if [ "${1-} ${2-}" = "pr list" ]; then
	[ "${3-}" = --repo=e2e/draft-conflict ] || exit 1
	echo '[{"number":101,"title":"Land the parser","author":{"login":"alice"}},{"number":102,"title":"Bump deps","author":{"login":"bob"}}]'
	exit 0
fi
# The PR block's finals lookup (e2e_seed_test.go blocks draft-conflict on #101): still open.
if [ "${1-} ${2-} ${3-} ${4-}" = "pr view 101 --repo=e2e/draft-conflict" ]; then
	echo '{"number":101,"state":"OPEN"}'
	exit 0
fi
# The merge-queue lookup runs in serve's own cwd (#202), so it is keyed by the
# node id pr view gave (PR_<worktree>), as real gh is.
if [ "${1-} ${2-} ${3-}" = "api graphql -f" ]; then
	case "${4-}" in
	id=PR_queued | id=PR_landing)
		echo '{"data":{"node":{"mergeQueueEntry":{"state":"QUEUED","position":1,"estimatedTimeToMerge":3600,"enqueuedAt":null},"timelineItems":{"nodes":[]}}}}'
		;;
	id=PR_queued-approval)
		echo '{"data":{"node":{"mergeQueueEntry":{"state":"QUEUED","position":2,"estimatedTimeToMerge":3600,"enqueuedAt":null},"timelineItems":{"nodes":[]}}}}'
		;;
	id=PR_draft-conflict) echo '{"data":{"node":{"mergeQueueEntry":null,"timelineItems":{"nodes":[]}}}}' ;;
	id=PR_ejected)
		echo '{"data":{"node":{"mergeQueueEntry":null,"timelineItems":{"nodes":[{"__typename":"RemovedFromMergeQueueEvent","reason":"merge conflict"}]}}}}'
		;;
	*) exit 1 ;;
	esac
	exit 0
fi
dir=$(basename "$(pwd)")
case "$dir" in queued | queued-approval | ejected | merged | landing | draft-conflict) ;; *) exit 1 ;; esac
case "${1-}" in
pr)
	if [ "$dir" = landing ]; then
		if [ -e ../landing.seen ]; then
			echo '{"id":"PR_'"$dir"'","number":42,"url":"https://github.com/e2e/landing/pull/42","state":"MERGED","mergedAt":"2026-01-01T00:00:00Z","statusCheckRollup":[]}'
		else
			touch ../landing.seen
			echo '{"id":"PR_'"$dir"'","number":42,"url":"https://github.com/e2e/landing/pull/42","state":"OPEN","mergeStateStatus":"CLEAN","statusCheckRollup":[]}'
		fi
		exit 0
	fi
	# merged: the stale failing rollup and DIRTY must not render for a finished PR (#204).
	if [ "$dir" = merged ]; then
		echo '{"id":"PR_'"$dir"'","state":"MERGED","mergeStateStatus":"DIRTY","statusCheckRollup":[{"__typename":"CheckRun","status":"COMPLETED","conclusion":"FAILURE"}]}'
	elif [ "$dir" = draft-conflict ]; then
		echo '{"id":"PR_'"$dir"'","state":"OPEN","isDraft":true,"mergeStateStatus":"DIRTY","statusCheckRollup":[{"__typename":"CheckRun","status":"COMPLETED","conclusion":"SUCCESS"}]}'
	else
		echo '{"id":"PR_'"$dir"'","state":"OPEN","mergeStateStatus":"CLEAN","statusCheckRollup":[{"__typename":"CheckRun","status":"COMPLETED","conclusion":"SUCCESS"}]}'
	fi
	;;
*) exit 1 ;;
esac
STUB
chmod +x "$tmp/bin/gh"
# A stub git gives draft-conflict a GitHub origin, so its row's block picker
# offers that repo's open PRs; every other call goes to the real git.
realgit=$(command -v git)
cat >"$tmp/bin/git" <<STUB
#!/bin/sh
if [ "\${1-}" = -C ] && [ "\$(basename "\${2-}")" = draft-conflict ] && [ "\${3-} \${4-} \${5-}" = "remote get-url origin" ]; then
	echo https://github.com/e2e/draft-conflict.git
	exit 0
fi
exec "$realgit" "\$@"
STUB
chmod +x "$tmp/bin/git"
export PATH="$tmp/bin:$PATH"

cd "$repo"
go build -o "$tmp/clodhopper" .
go test -count=1 -tags e2eseed -run '^TestE2ESeed$' .
# serve gets a throwaway HOME, so it never reads the developer's ~/.claude/sessions;
# this fixture names the needs row (swap.spec.ts, behavior.spec.ts).
mkdir -p "$tmp/home/.claude/sessions"
echo '{"sessionId":"e2e-needs-0000-1111-2222-333333333333","name":"fix-4265-a2 tighten the roster card for overlong session names"}' >"$tmp/home/.claude/sessions/9002.json"
# Not exec'd, so the EXIT trap outlives serve and removes $tmp.
# shellcheck disable=SC2086 # ${2-} is empty or exactly --enable-merge (checked above)
case "${2-}" in
--peers) HOME="$tmp/home" "$tmp/clodhopper" serve --host 127.0.0.1 --port "$1" --peers "$3" ;;
*) HOME="$tmp/home" "$tmp/clodhopper" serve --host 127.0.0.1 --port "$1" ${2-} ${2:+--pane-peek} ;;
esac
