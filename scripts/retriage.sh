#!/bin/bash
# Triages a failing seed: replays it twice at its commit (is it deterministic?), once at main (a seed
# draws other events on other code, so a pass there proves nothing), then runs a fresh range of the
# test's seeds at main and reports whether the same invariant still fires. With ISSUE=n it comments
# the report on that GitHub issue, or, while its verdict stays the same, edits its last one there, which notifies nobody. Heavy: on a machine with the resource ledger the range run goes
# through it.
#   scripts/retriage.sh <commit> <package> <Test> <seed> [range]
#   scripts/retriage.sh -list
# prints every open sweep issue's first seed as JSON, [{n, commit, pkg, test, seed}], in a workflow to GITHUB_OUTPUT as
# issues too.
# A bisect is not offered: one seed's events differ from commit to commit.
set -euo pipefail
if [ "${1:-}" = -list ]; then
	# In a file: an environment variable holds 128 KiB on Linux, and the texts of 50 issues pass that.
	open=$(mktemp)
	trap 'rm -f "$open"' EXIT
	gh issue list --state open --search 'sweep: in:title' --limit 50 --json number,title,body >"$open"
	issues=$(python3 - "$open" <<'PY'
import json, re, sys
out = []
issues = [i for i in json.load(open(sys.argv[1])) if i["title"].startswith("sweep: ")]
if not issues:
    print("retriage: no open sweep issue", file=sys.stderr)
for i in issues:
    r = re.search(r"go test (\S+) -run '\^(\w+)\$' -seed (\d+)", i["body"])
    c = re.search(r"git worktree add --detach \S+ ([0-9a-f]{7,40})", i["body"]) or re.search(r"\b([0-9a-f]{40})\b", i["body"])
    if r and c:
        out.append({"n": i["number"], "commit": c.group(1), "pkg": r.group(1), "test": r.group(2), "seed": r.group(3)})
    else:
        print(f"retriage: issue {i['number']} names no replay command and commit", file=sys.stderr)
print(json.dumps(out))
PY
	)
	echo "$issues"
	[ -z "${GITHUB_OUTPUT:-}" ] || echo "issues=$issues" >>"$GITHUB_OUTPUT"
	exit 0
fi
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
[[ -n ${ISSUE:-} ]] || exit 0
# A report's verdict: itself without what differs between two runs that found the same, main's commit, the
# range's size and seconds, the range's failing seed, and every number.
verdict() { tr -d '\r' | sed -E 's/at main [0-9a-f]+/at main/; s/ \([0-9?]+ seeds, [0-9]+ s\)//; s/; `go test .*`$//; s/[0-9]+/#/g'; }
last=$(gh api --paginate "repos/{owner}/{repo}/issues/$ISSUE/comments?per_page=100" \
	-q '.[] | select(.user.login == "github-actions[bot]" or .author_association == "OWNER") | select(.body | startswith("Triage of `")) | {id, body}' | jq -sc '.[-1] // empty')
if [[ -n $last && $(jq -r .body <<<"$last" | verdict) == "$(verdict <<<"$report")" ]]; then
	gh api -X PATCH "repos/{owner}/{repo}/issues/comments/$(jq .id <<<"$last")" -f body="$report" --silent
else
	gh issue comment "$ISSUE" --body "$report" >/dev/null
fi
