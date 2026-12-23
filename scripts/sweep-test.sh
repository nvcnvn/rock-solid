#!/bin/bash
# Checks scripts/sweep-next.sh, sweep-record.sh and sweep-part.sh -plan, sweep-canary.sh, test-health.sh -stale, and retriage.sh's list and verdict, offline, in a clone of this repository whose origin is a bare
# repository of the test's own, with curl (the open sweep issues) and gh stubbed.
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
# Git's background maintenance would still write into $tmp while it is removed, which fails the test.
export GIT_CONFIG_COUNT=2 GIT_CONFIG_KEY_0=maintenance.auto GIT_CONFIG_VALUE_0=false GIT_CONFIG_KEY_1=gc.auto GIT_CONFIG_VALUE_1=0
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
"run list "*) cat "$TMP/busy" 2>/dev/null || echo 0 ;;
"issue create "* | "issue comment "*) cat >"$TMP/issue" ;;
"issue list "*"--label canary"*) jq -Rsc '[{number: 12, body: .}]' "$TMP/issue" ;;
esac
GH
chmod +x "$tmp"/bin/* "$tmp/repo/scripts/sweep-follow.sh"
cd "$tmp/repo"
export CANARY_WAIT=0 PATH="$tmp/bin:$PATH" TMP="$tmp" GH_TOKEN=t GITHUB_API_URL=http://none GITHUB_REPOSITORY=o/r GITHUB_SERVER_URL=http://none GITHUB_RUN_ID=7
GITHUB_SHA=$(git rev-parse HEAD)
export GITHUB_SHA
unset GITHUB_OUTPUT RS_SWEEP_CANARY SWEEP_LEDGER SWEEP_FLAGS SWEEP_NOTE SWEEP_RUN
next() { scripts/sweep-next.sh "$@" 2>"$tmp/next.err" || { cat "$tmp/next.err" >&2; return 1; }; }
ledger() { git -C "$tmp/origin.git" show sweep-ledger:ledger.tsv; }
row() { printf '2026-12-09T00:00:00Z\t%s\t%s\t1000\t1\t10.0\t%s\t%s\n' "$1" "$2" "$3" "${4:--}"; }
base=$((1 << 29))

echo 1 >"$tmp/busy"
[ "$(next)" = "[]" ] || die "the hosted lane plans parts beside a gate"
next -night | jq -e 'length == 16' >/dev/null || die "a gate stops the night lane"
rm "$tmp/busy"
plan=$(GITHUB_OUTPUT=$tmp/output next)
[ "$(cat "$tmp/output")" = "parts=$plan" ] || die "the workflow is given $(cat "$tmp/output"), not the plan"
whole=$plan
canary=$(jq -r '.[0] | select(.canary == "1" and .tests == "TestTheFixedProtocolKeepsEveryAcknowledgedWrite") | .row' <<<"$plan")
[ "$canary" = $(((1 << 30) - (1 << 16))) ] || die "with no ledger the first part is not the canary: $plan"
! next -night | jq -e 'any(.[]; .canary)' >/dev/null || die "the night lane plans the hosted lane's canary"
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

next | jq -e --argjson b "$base" '[.[] | select(.scale == 1 and .canary == null) | .row] | .[:14] == [range($b + 1; $b + 16)] - [$b + 2] and length == 30' >/dev/null ||
	die "the next run does not sweep the parts the cancelled one did not finish: $(next)"

PARTS="[{\"row\": $base}]"
! scripts/sweep-record.sh -parts parts >"$tmp/out" 2>&1 || die "a finished part the plan lacks was dropped in silence: $(cat "$tmp/out")"
grep -q "2 parts were uploaded and 1 recorded" "$tmp/out" || die "the dropped part is not named: $(cat "$tmp/out")"

# A row cut short at the ledger's end stops no lane's plan, and the rows below go on lines of their own.
git -C "$tmp/seed" pull -q origin sweep-ledger
printf '2026-12-09T00:00:00Z\tcut\t53687' >>"$tmp/seed/ledger.tsv"
git -C "$tmp/seed" -c user.name=t -c user.email=t@t commit -qam cut
git -C "$tmp/seed" push -q origin sweep-ledger
next -night | jq -e 'length == 16' >/dev/null || die "a ledger line cut short stops the night lane's plan: $(cat "$tmp/next.err")"

# The canary for real, as the workflow runs it: a plan of one part, run, recorded, looked for. Its failure is found and
# its issue closed; recorded again at another commit with an issue that names another seed, it is lost, its issue still
# closed and no row says caught.
rm -r parts
part=$(jq -c '.[0]' <<<"$whole")
scripts/sweep-part.sh -plan "$part" >"$tmp/out" 2>&1 || die "a part whose tests failed is not one that finished: $(cat "$tmp/out")"
[ "$(ls parts)" = "sweep-part-$canary" ] || die "the part is in \"$(ls parts)\", not sweep-part-$canary"
PARTS="[$part]"
: >"$tmp/gh.log"
scripts/sweep-record.sh -parts parts >"$tmp/out" 2>&1 || die "recording a run's only part failed: $(cat "$tmp/out")"
grep -q "recorded 1 of the 1 parts" "$tmp/out" || die "a run's only part was not recorded: $(cat "$tmp/out")"
scripts/sweep-canary.sh parts >"$tmp/out" 2>&1 || die "the canary's failure was not found: $(cat "$tmp/out")"
failure=TestTheFixedProtocolKeepsEveryAcknowledgedWrite@$((canary * 10000))
grep -q "^issue create --title canary: .* --label canary" "$tmp/gh.log" || die "the canary's issue is not labelled apart: $(cat "$tmp/gh.log")"
grep -q "^issue close 12" "$tmp/gh.log" || die "the canary's issue stays open: $(cat "$tmp/gh.log")"
[ "$(ledger | tail -2 | cut -f3,7,8 | tr '\t\n' '  ')" = "$canary fail $failure $((canary + 1)) caught $failure " ] || die "the ledger's last rows are $(ledger | tail -2)"
! next | jq -e 'any(.[]; .canary)' >/dev/null || die "a canary is due again within the week"
GITHUB_SHA=0123456789012345678901234567890123456789
scripts/sweep-record.sh -parts parts >"$tmp/out" 2>&1 || die "recording the second canary failed: $(cat "$tmp/out")"
sed -i.bak 's/ -seed [0-9]* / -seed 78 /' "$tmp/issue"
: >"$tmp/gh.log"
! scripts/sweep-canary.sh parts >"$tmp/out" 2>&1 || die "a canary whose issue names another seed passed: $(cat "$tmp/out")"
grep -q "^issue close 12" "$tmp/gh.log" || die "a lost canary's issue stays open"
[ "$(ledger | grep -c caught)" = 1 ] || die "a lost canary is recorded as caught"
mkdir "$tmp/flat"
cp "parts/sweep-part-$canary/"* "$tmp/flat"
! scripts/sweep-record.sh -parts "$tmp/flat" >"$tmp/out" 2>&1 || die "a lone part unpacked without its folder was dropped in silence: $(cat "$tmp/out")"
PARTS="[{\"row\": $base}]"
scripts/sweep-canary.sh parts | grep -q "no canary ran" || die "a run with no canary looks for one"

# A part is finished only when seeds.sh reached its last line: one that stopped at a build, or whose modules never came,
# fails, says why and leaves no meta; one with a failing test leaves it, as does one whose download came at the third try.
cp scripts/seeds.sh "$tmp/seeds.sh"
real=$(command -v go)
cat >"$tmp/bin/go" <<GO
#!/bin/bash
if [ "\$1 \$2" = "mod download" ] && [ "\$(cat "\$TMP/misses" 2>/dev/null || echo 0)" -gt 0 ]; then
	echo \$((\$(cat "\$TMP/misses") - 1)) >"\$TMP/misses"
	echo "stream error: INTERNAL_ERROR"
	exit 1
fi
exec "$real" "\$@"
GO
chmod +x "$tmp/bin/go"
part() {
	printf '#!/bin/bash\n%s\n' "$2" >scripts/seeds.sh
	echo "$1" >"$tmp/misses"
	rm -rf parts
	DOWNLOAD_WAIT=0 scripts/sweep-part.sh -plan "{\"row\": $base, \"range\": 5, \"shard\": 0, \"shards\": 16, \"scale\": 1, \"tests\": \"\"}" >"$tmp/out" 2>&1
}
meta=parts/sweep-part-$base/meta
built='echo "ok internal/x TestX: part 0/16 of 1600 seeds in 9 s"; echo "FAIL internal/y [setup failed]"; exit 1'
! part 0 "$built" || die "a part that stopped at a build passed: $(cat "$tmp/out")"
[ ! -e "$meta" ] || die "a part that stopped at a build counts as finished"
grep -q '^::error::the part did not finish: .*setup failed' "$tmp/out" || die "a part that stopped at a build does not say so: $(cat "$tmp/out")"
failed='echo "FAIL internal/x TestX over part 0/16 of 1600 seeds"; echo "part 0/16 of 0 seeds in 9 s"; exit 1'
part 2 "$failed" || die "a part with a failing test, its modules at the third try, did not finish: $(cat "$tmp/out")"
[ "$(cut -d' ' -f3 "$meta")" = 1 ] || die "a part with a failing test has meta \"$(cat "$meta" 2>&1)\""
! part 9 "$failed" || die "a part whose modules never came passed"
[ ! -e "$meta" ] && grep -q '^::error::.*modules did not download.*INTERNAL_ERROR' "$tmp/out" || die "a part whose modules never came: $(cat "$tmp/out")"
! part 0 'kill -TERM $$' || die "a part ended by a signal passed"
[ ! -e "$meta" ] || die "a part ended by a signal counts as finished"
rm "$tmp/bin/go"
cp "$tmp/seeds.sh" scripts/seeds.sh

# The watch of the watch (scripts/test-health.sh -stale): quiet before the first check and while the last is at most 2 days
# old; past that one comment for each last check; and with the issue gone, one that opens it again.
cat >"$tmp/bin/gh" <<'GH'
#!/bin/bash
case "$1 $2" in
"issue list") [ ! -e "$TMP/body" ] || echo 5 ;;
"label list") cat "$TMP/label" ;;
"issue view") cat "$TMP/body"; [[ $* != *comments* ]] || cat "$TMP/comments" ;;
"issue comment") cat "${*: -1}" >>"$TMP/comments"; echo "$1 $2" >>"$TMP/gh.log" ;;
"issue create") cat "${*: -1}" >"$TMP/body"; echo "$1 $2" >>"$TMP/gh.log" ;;
*) echo "$*" >>"$TMP/gh.log" ;;
esac
GH
: >"$tmp/gh.log"
: >"$tmp/label"
: >"$tmp/comments"
stale() {
	scripts/test-health.sh -stale >"$tmp/out" 2>&1 || die "the watch of the watch failed $1: $(cat "$tmp/out")"
	[ "$(paste -sd, "$tmp/gh.log")" = "$2" ] || die "$1 the watch of the watch did \"$(paste -sd, "$tmp/gh.log")\", not \"$2\""
}
checked() { echo "**Last checked: $(jq -rn "now - $1 * 3600 | strftime(\"%Y-%m-%d %H:%M\")") UTC.** x" >"$tmp/body"; }
stale "before the first check" ""
checked 47
stale "47 hours after the last check" ""
checked 49
stale "49 hours after the last check" "issue comment"
grep -q '^@o the daily check' "$tmp/comments" || die "the comment mentions nobody: $(cat "$tmp/comments")"
stale "a day after it said so" "issue comment"
checked 60
stale "after another stop" "issue comment,issue comment"
rm "$tmp/body"
echo test-health >"$tmp/label"
stale "with the issue gone" "issue comment,issue comment,issue create"
stale "a day after it opened the issue" "issue comment,issue comment,issue create"

# The retriage lists its issues however long their texts are together: an environment variable holds 128 KiB on Linux.
cat >"$tmp/bin/gh" <<'GH'
#!/bin/bash
jq -nc '[range(50) | {number: ., title: "sweep: TestX fails at abc", body: ("go test ./internal/x -run \u0027^TestX$\u0027 -seed 7 at 0123456789012345678901234567890123456789 " + ("x" * 25000))}]'
GH
[ "$(scripts/retriage.sh -list 2>"$tmp/err" | jq length)" = 50 ] || die "the retriage does not list 50 long issues: $(cat "$tmp/err")"

# The retriage's verdict (scripts/retriage.sh): the same for two days' reports that found the same, so the second
# edits the first; another once the seed passes at main or another invariant breaks.
eval "$(grep '^verdict() ' "$root/scripts/retriage.sh")"
report() { printf 'Triage of `TestX` seed 7 at 53f34235:\n- seed 7 at main %s: %s\n- seed range 9 (500 seeds, %s s) at main %s: fail; invariant "b 3"; `go test ./internal/x -seed %s`\n' "$1" "$2" "$3" "$1" "$4"; }
day1=$(report d521fca0 'fail; invariant "a"' 263 4501 | verdict)
[ "$(report f9dd507c 'fail; invariant "a"' 187 4733 | sed 's/$/\r/' | verdict)" = "$day1" ] || die "a retriage that found the same comments again"
[ "$(report f9dd507c pass 187 4733 | verdict)" != "$day1" ] || die "a seed that passes at main now is no news"
[ "$(report f9dd507c 'fail; invariant "c"' 187 4733 | verdict)" != "$day1" ] || die "another invariant breaking is no news"
