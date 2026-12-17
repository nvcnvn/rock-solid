#!/bin/bash
# Checks scripts/sweep-next.sh, sweep-record.sh and sweep-canary.sh, and retriage.sh's verdict, offline, in a clone of this repository whose origin is a bare
# repository of the test's own, with curl (the open sweep issues) and gh stubbed.
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
die() { echo "sweep-test: $*" >&2; exit 1; }
mkdir "$tmp/bin"
git clone -q "$root" "$tmp/repo" 2>/dev/null
git init -q --bare "$tmp/origin.git"
git -C "$tmp/repo" remote set-url origin "$tmp/origin.git"
cp "$root"/scripts/*.sh "$tmp/repo/scripts/"
cp "$root"/tools/sweep/*.go "$tmp/repo/tools/sweep/"
printf '#!/bin/bash\necho "3 TestA TestB"\n' >"$tmp/repo/scripts/sweep-follow.sh"
printf '#!/bin/bash\necho "{\\"items\\": [{\\"title\\": \\"sweep: TestKnown fails at abc\\"}]}"\n' >"$tmp/bin/curl"
# The first gh call of a record job finds that another lane has pushed a row meanwhile.
cat >"$tmp/bin/gh" <<'GH'
#!/bin/bash
echo "$*" >>"$TMP/gh.log"
if [ -s "$TMP/rival" ]; then
	git clone -q -b sweep-ledger "$TMP/origin.git" "$TMP/other"
	cat "$TMP/rival" >>"$TMP/other/ledger.tsv"
	git -C "$TMP/other" -c user.name=t -c user.email=t@t commit -qam rival
	git -C "$TMP/other" push -q origin sweep-ledger
	rm "$TMP/rival"
fi
case "$1 $2 $*" in
"issue create "* | "issue comment "*) cat >"$TMP/issue" ;;
"issue list "*"--label canary"*) jq -Rsc '[{number: 12, body: .}]' "$TMP/issue" ;;
esac
GH
chmod +x "$tmp"/bin/* "$tmp/repo/scripts/sweep-follow.sh"
cd "$tmp/repo"
export CANARY_WAIT=0 PATH="$tmp/bin:$PATH" TMP="$tmp" GH_TOKEN=t GITHUB_API_URL=http://none GITHUB_REPOSITORY=o/r GITHUB_SERVER_URL=http://none GITHUB_RUN_ID=7
GITHUB_SHA=$(git rev-parse HEAD)
export GITHUB_SHA
ledger() { git -C "$tmp/origin.git" show sweep-ledger:ledger.tsv; }
row() { printf '2026-12-09T00:00:00Z\t%s\t%s\t1000\t1\t10.0\t%s\t%s\n' "$1" "$2" "$3" "${4:--}"; }
base=$((1 << 29))

plan=$(scripts/sweep-next.sh)
canary=$(jq -r '.[0] | select(.canary == "1" and .tests == "TestTheFixedProtocolKeepsEveryAcknowledgedWrite") | .row' <<<"$plan")
[ "$canary" = $(((1 << 30) - (1 << 16))) ] || die "with no ledger the first part is not the canary: $plan"
! scripts/sweep-next.sh -night | jq -e 'any(.[]; .canary)' >/dev/null || die "the night lane plans the hosted lane's canary"
jq -e '[.[] | select(.canary)] | length == 1' <<<"$plan" >/dev/null || die "the plan has more than one canary: $plan"
plan=$(jq -c '.[1:]' <<<"$plan")
[ "$(jq length <<<"$plan")" = 32 ] || die "with no ledger and recent changes the plan is not 16 parts of each kind: $plan"
jq -e '(.[0] | .tests == "" and .scale == 1 and .shard == 0 and .shards == 16) and (.[1] | .tests == "TestA TestB" and .scale == 3) and .[0].range != .[1].range and ([.[].row] | unique | length) == 32' \
	<<<"$plan" >/dev/null || die "the two kinds of part do not alternate, or share a row: $plan"

# A cancelled run: parts 0 and 2 finished, the second with a failing test, part 1 left nothing.
PARTS="[{\"row\": $base}, {\"row\": $((base + 1))}, {\"row\": $((base + 2))}]"
export PARTS
for i in 0 2; do mkdir -p "parts/sweep-part-$((base + i))"; done
echo "ok internal/x TestX: part 0/16 of 1600 seeds in 9 s" >"parts/sweep-part-$base/seeds.log"
echo "60 4 0" >"parts/sweep-part-$base/meta"
printf '    x.go:1: replay: go test ./internal/x -run ^TestX$ -seed 41\nFAIL internal/x TestX over part 2/16 of 1600 seeds\n' >"parts/sweep-part-$((base + 2))/seeds.log"
echo "60 4 1" >"parts/sweep-part-$((base + 2))/meta"
git clone -q "$tmp/origin.git" "$tmp/seed" 2>/dev/null
git -C "$tmp/seed" checkout -q --orphan sweep-ledger
row old 5 ok >"$tmp/seed/ledger.tsv"
git -C "$tmp/seed" add ledger.tsv
git -C "$tmp/seed" -c user.name=t -c user.email=t@t commit -qm first
git -C "$tmp/seed" push -q origin sweep-ledger
row rival $((1 << 30)) ok >"$tmp/rival"
scripts/sweep-record.sh -parts parts >"$tmp/out" 2>&1 || die "recording two finished parts failed: $(cat "$tmp/out")"
got=$(ledger | cut -f3,4,7,8 | tr '\t\n' '  ')
want="5 1000 ok - $((1 << 30)) 1000 ok - $base 100 ok - $((base + 2)) 0 fail TestX@41 "
[ "$got" = "$want" ] || die "the ledger holds \"$got\", want \"$want\""
[ "$(grep -c '^issue create' "$tmp/gh.log")" = 1 ] || die "one failing test opened not one issue: $(cat "$tmp/gh.log")"

scripts/sweep-next.sh | jq -e --argjson b "$base" '[.[] | select(.scale == 1 and .canary == null) | .row] | .[:14] == [range($b + 1; $b + 16)] - [$b + 2] and length == 30' >/dev/null ||
	die "the next run does not sweep the parts the cancelled one did not finish: $(scripts/sweep-next.sh)"

PARTS="[{\"row\": $base}]"
! scripts/sweep-record.sh -parts parts >"$tmp/out" 2>&1 || die "a finished part the plan lacks was dropped in silence: $(cat "$tmp/out")"
grep -q "2 parts were uploaded and 1 recorded" "$tmp/out" || die "the dropped part is not named: $(cat "$tmp/out")"

# The canary's failure is recorded and its issue found and closed; recorded again at another commit with an issue
# that names another seed, it is lost, its issue still closed and no row says caught.
test=TestTheFixedProtocolKeepsEveryAcknowledgedWrite
rm -r parts
mkdir -p "parts/sweep-part-$canary"
printf '    x.go:1: replay: go test ./internal/sim/toy -run ^%s$ -seed 77 -seeds.first=70\nFAIL internal/sim/toy %s over 100 seeds\n' $test $test >"parts/sweep-part-$canary/seeds.log"
echo "1 4 1" >"parts/sweep-part-$canary/meta"
echo "$test 2" >"parts/sweep-part-$canary/replayed"
PARTS="[{\"row\": $canary, \"canary\": \"1\"}]"
: >"$tmp/gh.log"
scripts/sweep-record.sh -parts parts >"$tmp/out" 2>&1 || die "recording the canary failed: $(cat "$tmp/out")"
scripts/sweep-canary.sh parts >"$tmp/out" 2>&1 || die "the canary's failure was not found: $(cat "$tmp/out")"
grep -q "^issue create --title canary: .* --label canary" "$tmp/gh.log" || die "the canary's issue is not labelled apart: $(cat "$tmp/gh.log")"
grep -q "^issue close 12" "$tmp/gh.log" || die "the canary's issue stays open: $(cat "$tmp/gh.log")"
[ "$(ledger | tail -2 | cut -f3,7,8 | tr '\t\n' '  ')" = "$canary fail $test@77 $((canary + 1)) caught $test@77 " ] || die "the ledger's last rows are $(ledger | tail -2)"
! scripts/sweep-next.sh | jq -e 'any(.[]; .canary)' >/dev/null || die "a canary is due again within the week"
GITHUB_SHA=0123456789012345678901234567890123456789
scripts/sweep-record.sh -parts parts >"$tmp/out" 2>&1 || die "recording the second canary failed: $(cat "$tmp/out")"
sed -i.bak 's/-seed 77/-seed 78/' "$tmp/issue"
: >"$tmp/gh.log"
! scripts/sweep-canary.sh parts >"$tmp/out" 2>&1 || die "a canary whose issue names another seed passed: $(cat "$tmp/out")"
grep -q "^issue close 12" "$tmp/gh.log" || die "a lost canary's issue stays open"
[ "$(ledger | grep -c caught)" = 1 ] || die "a lost canary is recorded as caught"
PARTS="[{\"row\": $base}]"
scripts/sweep-canary.sh parts | grep -q "no canary ran" || die "a run with no canary looks for one"

# The retriage's verdict (scripts/retriage.sh): the same for two days' reports that found the same, so the second
# edits the first; another once the seed passes at main or another invariant breaks.
eval "$(grep '^verdict() ' "$root/scripts/retriage.sh")"
report() { printf 'Triage of `TestX` seed 7 at 53f34235:\n- seed 7 at main %s: %s\n- seed range 9 (500 seeds, %s s) at main %s: fail; invariant "b 3"; `go test ./internal/x -seed %s`\n' "$1" "$2" "$3" "$1" "$4"; }
day1=$(report d521fca0 'fail; invariant "a"' 263 4501 | verdict)
[ "$(report f9dd507c 'fail; invariant "a"' 187 4733 | sed 's/$/\r/' | verdict)" = "$day1" ] || die "a retriage that found the same comments again"
[ "$(report f9dd507c pass 187 4733 | verdict)" != "$day1" ] || die "a seed that passes at main now is no news"
[ "$(report f9dd507c 'fail; invariant "c"' 187 4733 | verdict)" != "$day1" ] || die "another invariant breaking is no news"
