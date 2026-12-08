#!/bin/bash
# Triages a failing seed: replays it twice at its commit (is it deterministic?), once at main (a seed
# draws other events on other code, so a pass there proves nothing), then runs a fresh range of the
# test's seeds at main and reports whether the same invariant still fires. With ISSUE=n it comments
# the report on that GitHub issue. Heavy: on a machine with the resource ledger the range run goes
# through it.
#   scripts/retriage.sh <commit> <package> <Test> <seed> [range]
# A bisect is not offered: one seed's events differ from commit to commit.
set -euo pipefail
commit=${1:?usage: $0 <commit> <package> <Test> <seed> [range]} pkg=${2:?} test=${3:?} seed=${4:?} rng=${5:-9}
pkg=./${pkg#./}
root=$(git rev-parse --show-toplevel)
tmp=$(mktemp -d)
trap 'git -C "$root" worktree remove --force "$tmp/at" 2>/dev/null; git -C "$root" worktree remove --force "$tmp/main" 2>/dev/null; rm -rf "$tmp"' EXIT
git -C "$root" fetch -q origin main || echo "retriage: fetch failed; using the local origin/main" >&2
git -C "$root" worktree add -q --detach "$tmp/at" "$commit"
git -C "$root" worktree add -q --detach "$tmp/main" origin/main

# why names a failure by its invariant or panic, else by the failing test's first line; same compares
# two names with their numbers masked, so that two seeds breaking one rule match.
why() {
	{ grep -m1 -o -E '(invariant "[^"]*"|panic: .*)' "$1" ||
		grep -m1 -A1 -- '--- FAIL' "$1" | tail -1 | sed -E 's/^ *[a-z_]+\.go:[0-9]+: //'; } |
		cut -c1-200 | grep . || echo "no message"
}
same() { [[ $(sed -E 's/[0-9]+/#/g' <<<"$1") == "$(sed -E 's/[0-9]+/#/g' <<<"$2")" ]]; }
replay() {
	if (cd "$1" && go test -count=1 "$pkg" -run "^$test\$" -seed "$seed" >"$2" 2>&1); then
		grep -q 'no tests to run' "$2" && echo "fail (no such test)" || echo pass
	else
		echo fail
	fi
}

r1=$(replay "$tmp/at" "$tmp/at1") r2=$(replay "$tmp/at" "$tmp/at2")
want=$(why "$tmp/at1")
rm=$(replay "$tmp/main" "$tmp/m1")
main=$(git -C "$tmp/main" rev-parse --short=8 HEAD)
echo "retriage: at ${commit:0:8} $r1, $r2; at main $main $rm; running a range at main" >&2
ledger=()
[[ -x ~/.claude/bin/res ]] && ledger=(~/.claude/bin/res run --cpu 4 --mem 6 --name "triage: $test" --)
start=$SECONDS
(cd "$tmp/main" && SEEDS_RANGE=$rng "${ledger[@]}" scripts/seeds.sh "$test" >"$tmp/range" 2>&1) && range=pass || range=fail
took=$((SECONDS - start))
count=$(grep -m1 -o -E '(of )?[0-9]+ seeds' "$tmp/range" | grep -o -E '[0-9]+' || echo "?")
got=$(grep -q -- '--- FAIL' "$tmp/range" && why "$tmp/range" || echo -)
again=$(grep -m1 -o 'replay: .*' "$tmp/range" || echo -)

report="Triage of \`$test\` seed $seed at ${commit:0:8}:
- at ${commit:0:8}, twice: $r1, $r2 ($( [[ $r1 == "$r2" ]] && echo deterministic || echo NOT deterministic)); $want
- seed $seed at main $main: $rm$( [[ $rm == fail ]] && echo "; $(why "$tmp/m1")")
- seed range $rng ($count seeds, $took s) at main $main: $range$( [[ $range == fail ]] && echo "; $got; \`${again#replay: }\`")
- same invariant at main: $( [[ $range == fail ]] && same "$got" "$want" && echo "yes, in the range" || { [[ $rm == fail ]] && same "$(why "$tmp/m1")" "$want" && echo "yes, by seed $seed only" || echo "not seen"; })"
echo "$report"
[[ -z ${ISSUE:-} ]] || gh issue comment "$ISSUE" --body "$report" >/dev/null
