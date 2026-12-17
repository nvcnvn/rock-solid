#!/bin/bash
# ghrun-selftest.sh: checks ghrun.sh's ghrun_conclusion and ghrun_cancel against two runs of 2026-12-10, cut to
# the fields they read, with gh stubbed: no API call, nothing cancelled.
set -uo pipefail
here=$(cd "$(dirname "$0")" && pwd)
. "$here/ghrun.sh"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
export GHRUN_CANCEL_LOG=$tmp/cancelled.log
cat >"$tmp/gate-48475987829.json" <<'J'
{"conclusion":"cancelled","displayTitle":"chunkstore: a gate's commit","headBranch":"gate/slotrot-f87cbd","workflowName":"gate",
"jobs":[{"name":"changes","conclusion":"success"},{"name":"test (rest)","conclusion":"cancelled"},{"name":"wait","conclusion":"skipped"},
{"name":"lint","conclusion":"cancelled"},{"name":"gate","conclusion":"failure"}]}
J
cat >"$tmp/try-48479738391.json" <<'J'
{"conclusion":"","displayTitle":"try try/imagesrc-sw10 464f140f127ce8bd4266fb7a2174f693fa6817f2","headBranch":"main","workflowName":"try",
"jobs":[{"name":"try (0)","conclusion":""}]}
J
fail=0
check() { [ "$2" = "$3" ] || { echo "FAIL $1: got '$2', want '$3'"; fail=1; }; }

# gh run view <id> ... -q <expr> reads $tmp/*-<id>.json; gh run cancel <id> records the id.
gh() {
	local q='' f
	case "$1 $2" in
	"run view")
		f=$(ls "$tmp"/*-"$3".json 2>/dev/null | head -1)
		[ -n "$f" ] || return 1
		while [ $# -gt 0 ]; do [ "$1" = -q ] && q=$2; shift; done
		jq -r "${q:-.}" "$f" ;;
	"run cancel") echo "$3" >>"$tmp/cancels" ;;
	*) return 1 ;;
	esac
}

# Gate 48475987829 attempt 1: test (rest) failed, cancelled its own run (gate.yml), and the gate job failed.
check "conclusion of a gate a failed job cancelled" "$(ghrun_conclusion 48475987829)" failure

ghrun_cancel 48479738391 try try/imagesrc-sw9 test 2>/dev/null
check "try run on another branch" "$(cat "$tmp/cancels" 2>/dev/null)" ""
ghrun_cancel 48475987829 sweep main test 2>/dev/null
check "gate run asked as a sweep" "$(cat "$tmp/cancels" 2>/dev/null)" ""
ghrun_cancel 1 try try/x test 2>/dev/null
check "unreadable run" "$(cat "$tmp/cancels" 2>/dev/null)" ""
ghrun_cancel 48479738391 try try/imagesrc-sw10 "selftest"
check "try run on its branch" "$(cat "$tmp/cancels" 2>/dev/null)" 48479738391
check "cancel logged" "$(cut -d' ' -f2- "$GHRUN_CANCEL_LOG")" "ghrun-selftest: cancelled run 48479738391 try try/imagesrc-sw10: selftest"

[ $fail = 0 ] && echo "ghrun-selftest: ok"
exit $fail
