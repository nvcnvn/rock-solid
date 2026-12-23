#!/bin/bash
# Checks scripts/seeds-full-due.sh offline: a throwaway repository of 12 commits, 11 of them gate tips, and gh
# stubbed to list those tips and the gate and try runs in $tmp/busy-<workflow>.json; then scripts/seeds.sh's choice of
# start seed and of the tests it was named, with go stubbed.
set -euo pipefail
script=$(cd "$(dirname "$0")" && pwd)/seeds-full-due.sh
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir "$tmp/bin" "$tmp/repo"
cat >"$tmp/bin/gh" <<'GH'
#!/bin/bash
wf= q=.
while [ $# -gt 0 ]; do
	case $1 in --workflow) wf=$2 ;; -q) q=$2 ;; esac
	shift
done
case " $* $q " in *headSha*) exec cat "$TMP/tips" ;; esac
jq -r "$q" "$TMP/busy-$wf.json"
GH
chmod +x "$tmp/bin/gh"
cd "$tmp/repo"
git init -q
for i in $(seq 0 11); do git -c user.name=t -c user.email=t@t commit -q --allow-empty -m "c$i"; done
read -r -a shas <<<"$(git rev-list --reverse HEAD | paste -s -d " " -)"
c() { echo "${shas[$1]}"; }
# Commits 1 to 11 landed by gate tips; commit 0 is the full run's.
for i in $(seq 1 11); do c "$i"; done >"$tmp/tips"
echo '[]' | tee "$tmp/busy-gate.yml.json" >"$tmp/busy-try.yml.json"
row() { printf '2026-12-09T00:00:00Z\t%s\t0\t1000\t6\t100.0\t%s\t\n' "$1" "$2"; }
due() {
	local what=$1 want=$2 head=$3 got
	git checkout -q --detach "$(c "$head")"
	got=$(env PATH="$tmp/bin:$PATH" TMP="$tmp" "$script" "$tmp/ledger")
	[[ $got == $want ]] || { echo "seeds-full-due-test: $what: \"$got\", want \"$want\"" >&2; exit 1; }
}
: >"$tmp/ledger"
due "an empty ledger" "no full run of the gate's seeds recorded yet" 11
row "$(c 0)" ok >"$tmp/ledger"
due "no landing since the full run" "" 0
due "10 landings" "10 landings in *" 10
due "11 landings" "11 landings in $(c 0 | cut -c1-12)..$(c 11 | cut -c1-12)" 11
due "1 landing, the window empty" "1 landings in *, in an empty window" 1
echo '[{"status": "queued", "startedAt": "2999-01-01T00:00:00Z"}]' >"$tmp/busy-gate.yml.json"
due "1 landing, a gate queued" "" 1
due "10 landings, a gate queued" "10 landings in *" 10
echo '[]' >"$tmp/busy-gate.yml.json"
echo '[{"status": "in_progress", "startedAt": "2999-01-01T00:00:00Z"}]' >"$tmp/busy-try.yml.json"
due "1 landing, a try run going" "" 1
echo '[{"status": "queued", "startedAt": "2000-01-01T00:00:00Z"}]' >"$tmp/busy-try.yml.json"
due "1 landing, a try run stuck for hours" "1 landings in *, in an empty window" 1
echo '[]' >"$tmp/busy-try.yml.json"
echo '[{"status": "in_progress", "startedAt": "2000-01-01T00:00:00Z"}]' >"$tmp/busy-gate.yml.json"
due "1 landing, a gate running for hours" "" 1
echo '[]' >"$tmp/busy-gate.yml.json"
{ row "$(c 0)" ok; row "$(c 5)" incomplete; } >"$tmp/ledger"
due "a cut-short full run since" "10 landings in *" 10
due "a cut-short full run at main's tip" "" 5
{ row "$(c 0)" ok; row "$(c 5)" fail; } >"$tmp/ledger"
due "a failed full run counts as a run" "5 landings in *" 10
# A full run is a row of the regression lane, range 0 or one from 2^32; the hosted sweep's rows are not.
{ row "$(c 0)" ok; row "$(c 5)" ok | sed 's/\t0\t/\t4294967297\t/'; row "$(c 7)" ok | sed 's/\t0\t/\t12\t/'; } >"$tmp/ledger"
due "a full run at a moved range" "5 landings in $(c 5 | cut -c1-12)..*" 10
due "a full run at a moved range at main's tip" "" 5
row "$(git -c user.name=t -c user.email=t@t commit-tree -m lost "$(git write-tree)")" ok >"$tmp/ledger"
due "a full run's commit main lost" "the last full run's commit * is not on main" 11
# A part that died with no failing test (the build broke, a module download timed out) ran few of its seeds and opens
# no issue (tools/sweep record): it is not a full run, and the landings before it stay counted.
root=$(dirname "$script")/..
mkdir "$tmp/part"
printf 'go: github.com/zeebo/xxh3@v1.1.0: dial tcp: i/o timeout\n' >"$tmp/part/seeds.log"
echo "5 4 1" >"$tmp/part/meta"
row "$(c 0)" ok >"$tmp/ledger"
(cd "$root" && go run ./tools/sweep record -dry-run -ledger "$tmp/ledger" -commit "$(c 5)" -range 0 -jobs 1 -run u "$tmp/part") >/dev/null
due "a full run that died with no failing test since" "10 landings in *" 10
# seeds-main.yml's full run is the regression lane's next range, which gates run once it passed: seeds.sh's
# SEEDS_RANGE=r and a gate's unit of range r (a fourth word) run the same seeds, r times the count on. A fake go
# builds test binaries that log their arguments.
mkdir "$tmp/go"
cat >"$tmp/go/go" <<'GO'
#!/bin/bash
[ "$1 $2 $3" = "test -c -o" ] || exit 0
printf '#!/bin/bash\necho "$@" >>"$TMP/args"\n' >"$4"
chmod +x "$4"
GO
chmod +x "$tmp/go/go"
grep -q 'SEEDS_RANGE: ${{ needs.plan.outputs.range }}' "$root/.github/workflows/seeds-main.yml" ||
	{ echo "seeds-main-test: seeds-main.yml runs another range than its plan's" >&2; exit 1; }
env PATH="$tmp/go:$PATH" TMP="$tmp" SEEDS_RANGE=4294967299 SHARD=1 SHARDS=2 JOBS=1 "$root/scripts/seeds.sh" TestPoolIsFirstFit >/dev/null
env PATH="$tmp/go:$PATH" TMP="$tmp" JOBS=1 UNITS="internal/core TestPoolIsFirstFit 1/2 4294967299" "$root/scripts/seeds.sh" >/dev/null
[ "$(sort -u "$tmp/args" | grep -c -- '-seeds 10000 -seeds\.first 42949672990000 -seeds\.shard 1/2$')" = 1 ] && [ "$(grep -c . "$tmp/args")" = 2 ] ||
	{ echo "seeds-full-due-test: SEEDS_RANGE and a gate's unit of one range ran other seeds: $(cat "$tmp/args")" >&2; exit 1; }
# A unit with a fourth and fifth word runs that many seeds from that seed: a gate's fresh seeds.
: >"$tmp/args"
env PATH="$tmp/go:$PATH" TMP="$tmp" JOBS=1 UNITS="internal/core TestPoolIsFirstFit 0/4 21474836480000 70000" "$root/scripts/seeds.sh" >/dev/null
grep -q -- '-seeds 70000 -seeds\.first 21474836480000 -seeds\.shard 0/4$' "$tmp/args" ||
	{ echo "seeds-full-due-test: a unit of 70000 seeds from 21474836480000 ran other seeds: $(cat "$tmp/args")" >&2; exit 1; }
# A fresh unit that fails lets the others run, and its FAIL line names its replay; scripts/seeds-fresh.sh replays it at
# main's tip (MAIN): failing there too, it opens a sweep issue (here -dry-run) and passes the gate; passing there, or any
# other failure, fails it; after a seed main fails too, the rest of the unit's seeds run and are judged, until 3 failed at
# MAIN. A fake test binary fails a run whose arguments hold -seeds.first on its first seed plus 3 (with a file
# rest-passes, only a run from 21474836480000; with rest-crashes, any other run exits 2 with no replay); any other run's
# output ends mid-line, so its FAIL line is glued to it. A fake go at MAIN fails a replay while MAIN holds a file "fails".
real=$(command -v go)
mkdir "$tmp/fgo" "$tmp/main"
cat >"$tmp/fgo/test" <<'BIN'
#!/bin/bash
echo "$@" >>"$TMP/args"
first=$(grep -oE -- '-seeds\.first [0-9]+' <<<"$*" | cut -d' ' -f2)
[ -n "$first" ] || exit 0
[ -e "$TMP/rest-passes" ] && [ "$first" != 21474836480000 ] && exit 0
[ -e "$TMP/rest-crashes" ] && [ "$first" != 21474836480000 ] && exit 2
echo "    seeds.go:62: replay: go test ./internal/core -run '^TestPoolIsFirstFit$' -seed $((first + 3))"
[ "$first" = 21474836480000 ] || printf 'a line cut short'
exit 1
BIN
cat >"$tmp/fgo/go" <<GO
#!/bin/bash
case "\$1 \$2" in
run*) exec "$real" "\$@" ;;
"test -c") cp "$tmp/fgo/test" "\$4" ;;
test*) [ ! -e fails ] || { echo "--- FAIL: TestPoolIsFirstFit"; exit 1; } ;;
esac
GO
chmod +x "$tmp/fgo/go" "$tmp/fgo/test"
git -C "$tmp/main" init -q && git -C "$tmp/main" -c user.name=t -c user.email=t@t commit -q --allow-empty -m main
: >"$tmp/args"
rc=0
units="internal/core TestPoolIsFirstFit 0/1 21474836480000 70000
internal/core TestPoolIsFirstFit 0/1"
env PATH="$tmp/fgo:$PATH" TMP="$tmp" JOBS=1 UNITS="$units" "$root/scripts/seeds.sh" >"$tmp/seeds.log" 2>&1 || rc=$?
[ "$rc" != 0 ] && [ "$(grep -c . "$tmp/args")" = 2 ] &&
	grep -qx "FAIL internal/core TestPoolIsFirstFit over part 0/1 of 70000 fresh seeds from 21474836480000: go test ./internal/core -run '^TestPoolIsFirstFit\$' -seed 21474836480003" "$tmp/seeds.log" ||
	{ echo "seeds-full-due-test: a failing fresh unit: exit $rc, $(cat "$tmp/seeds.log")" >&2; exit 1; }
# With FRESH_MAIN, the gate's checkout of main's tip, a fresh seed main passes stops the run at once, judged; one main
# fails too lets the others run.
: >"$tmp/args"
rc=0
env PATH="$tmp/fgo:$PATH" TMP="$tmp" JOBS=1 UNITS="$units" FRESH_MAIN="$tmp/main" "$root/scripts/seeds.sh" >"$tmp/early.log" 2>&1 || rc=$?
[ "$rc" != 0 ] && [ "$(grep -c . "$tmp/args")" = 1 ] && grep -q "of 70000 fresh seeds from 21474836480000, a seed main's tip passes: go test " "$tmp/early.log" ||
	{ echo "seeds-full-due-test: a fresh seed main passes, judged in seeds.sh: exit $rc, $(cat "$tmp/early.log")" >&2; exit 1; }
touch "$tmp/main/fails"
: >"$tmp/args"
env PATH="$tmp/fgo:$PATH" TMP="$tmp" JOBS=1 UNITS="$units" FRESH_MAIN="$tmp/main" "$root/scripts/seeds.sh" >"$tmp/tagged.log" 2>&1 || true
rm "$tmp/main/fails"
grep -q "seed 21474836480003, fails at main's tip too$" "$tmp/tagged.log" ||
	{ echo "seeds-full-due-test: a fresh seed main fails too, untagged: $(cat "$tmp/tagged.log")" >&2; exit 1; }
[ "$(grep -c . "$tmp/args")" = 2 ] ||
	{ echo "seeds-full-due-test: a fresh seed main fails too, judged in seeds.sh, stopped the other units: $(cat "$tmp/args")" >&2; exit 1; }
# So is a seed of a range main passed before (a unit given its range, here 3,221,225,472 of 10,000 seeds: from 32212254720000), with its own words.
: >"$tmp/args"
runits="internal/core TestPoolIsFirstFit 0/1 3221225472
internal/core TestPoolIsFirstFit 0/1"
ranged() { env PATH="$tmp/fgo:$PATH" TMP="$tmp" JOBS=1 UNITS="$runits" "$@" "$root/scripts/seeds.sh" 2>&1 || true; }
ranged FRESH_MAIN="$tmp/main" >"$tmp/rangepass.log"
[ "$(grep -c . "$tmp/args")" = 1 ] && grep -q "of 10000 seeds from 32212254720000, a seed main's tip passes: go test " "$tmp/rangepass.log" ||
	{ echo "seeds-full-due-test: a seed of the ledger's range main passes: $(cat "$tmp/rangepass.log")" >&2; exit 1; }
touch "$tmp/main/fails"; : >"$tmp/args"
ranged FRESH_MAIN="$tmp/main" >"$tmp/ranged.log"
rm "$tmp/main/fails"
[ "$(grep -c . "$tmp/args")" = 2 ] && grep -q "of 10000 seeds from 32212254720000: go test .* -seed 32212254720003, fails at main's tip too$" "$tmp/ranged.log" ||
	{ echo "seeds-full-due-test: a seed of the ledger's range main fails too: $(cat "$tmp/ranged.log")" >&2; exit 1; }
: >"$tmp/args"
ranged >"$tmp/alone.log"
[ "$(grep -c . "$tmp/args")" = 1 ] || { echo "seeds-full-due-test: a range's failing seed does not stop a run with no main to judge it: $(cat "$tmp/alone.log")" >&2; exit 1; }
# Main broke the test for seeds 3, 7 and 11 of the range it passed, and the change for seed 15, which main passes: the change is told.
mkdir "$tmp/both" "$tmp/bothmain" && git -C "$tmp/bothmain" init -q && git -C "$tmp/bothmain" -c user.name=t -c user.email=t@t commit -q --allow-empty -m main
cat >"$tmp/both/test" <<'BIN'
#!/bin/bash
first=$(grep -oE -- '-seeds\.first [0-9]+' <<<"$*" | cut -d' ' -f2) n=$(grep -oE -- '-seeds [0-9]+' <<<"$*" | cut -d' ' -f2)
for s in 3 7 11 15; do
	s=$((32212254720000 + s))
	((s < first || s >= first + n)) || { echo "    seeds.go:62: replay: go test ./internal/core -run '^TestPoolIsFirstFit$' -seed $s"; exit 1; }
done
BIN
cat >"$tmp/both/go" <<GO
#!/bin/bash
case "\$1 \$2" in
run*) exec "$(command -v go)" "\$@" ;;
"test -c") cp "$tmp/both/test" "\$4" ;;
test*15) ;;
test*) echo "--- FAIL: TestPoolIsFirstFit"; exit 1 ;;
esac
GO
chmod +x "$tmp/both/go" "$tmp/both/test"
bunits="internal/core TestPoolIsFirstFit 0/1 3221225472"
env PATH="$tmp/both:$PATH" JOBS=1 UNITS="$bunits" FRESH_MAIN="$tmp/bothmain" "$root/scripts/seeds.sh" >"$tmp/both.log" 2>&1 || true
# leftrange WHAT SECS WANT...: seeds-fresh.sh with SECS for its reruns fails that gate, saying each WANT.
leftrange() {
	local what=$1 secs=$2 got rc=0
	shift 2
	got=$(env PATH="$tmp/both:$PATH" SWEEP_FLAGS=-dry-run GITHUB_SHA=feedface FRESH_RERUN_SECS="$secs" UNITS="$bunits" "$root/scripts/seeds-fresh.sh" "$tmp/both.log" "$tmp/bothmain" 2>&1) || rc=$?
	[ "$rc" != 0 ] || { echo "seeds-full-due-test: a seed of main's range that the change breaks and main passes, $what: exit 0: $(grep -v '^gh\|^$' <<<"$got" | grep 'seed' | cut -c1-200)" >&2; exit 1; }
	for p in "Main's bug comes first" "$@"; do grep -qF -- "$p" <<<"$got" || { echo "seeds-full-due-test: $what: no \"$p\" in: $got" >&2; exit 1; }; done
	! grep -q "fresh seeds\|a bug main has" <<<"$got" || { echo "seeds-full-due-test: $what: seeds main passed before are called fresh: $got" >&2; exit 1; }
}
leftrange "behind three main broke" 1500 "seed 32212254720011 fails at main's tip" "3 of the seeds main passed before fail at main's tip too; seeds 32212254720012 to 32212254729999 are left unrun"
leftrange "past the reruns' time" 0 "the reruns' time ran out; seeds 32212254720004 to 32212254729999 are left unrun"
# A unit's failure that stops the run ends the units still running: here part 0/2 would end after 2 s.
mkdir "$tmp/sgo"
printf '#!/bin/bash\ncase "$*" in *0/2) sleep 2; touch "$TMP/survived" ;; *) exit 1 ;; esac\n' >"$tmp/sgo/test"
printf '#!/bin/bash\ncp "%s/sgo/test" "$4"\n' "$tmp" >"$tmp/sgo/go"
chmod +x "$tmp/sgo/go" "$tmp/sgo/test"
env PATH="$tmp/sgo:$PATH" TMP="$tmp" JOBS=2 UNITS="internal/core TestPoolIsFirstFit 0/2
internal/core TestPoolIsFirstFit 1/2" "$root/scripts/seeds.sh" >/dev/null 2>&1 && { echo "seeds-full-due-test: a failing unit passed" >&2; exit 1; }
sleep 3
[ ! -e "$tmp/survived" ] || { echo "seeds-full-due-test: a unit ran on after another's failure stopped the run" >&2; exit 1; }
judge() {
	local what=$1 want=$2 log=$3 got rc=0
	shift 3
	got=$(env PATH="$tmp/fgo:$PATH" TMP="$tmp" SWEEP_FLAGS=-dry-run GITHUB_SHA=feedface UNITS="$units" ${jenv:-} \
		"$root/scripts/seeds-fresh.sh" "$log" "$tmp/main" 2>&1) || rc=$?
	[ "$rc" = "$want" ] || { echo "seeds-full-due-test: seeds-fresh.sh, $what: exit $rc, want $want: $got" >&2; exit 1; }
	for p in "$@"; do grep -qF -- "$p" <<<"$got" || { echo "seeds-full-due-test: seeds-fresh.sh, $what: no \"$p\" in: $got" >&2; exit 1; }; done
}
judge "a fresh seed main passes" 1 "$tmp/seeds.log" "passes at main's tip"
judge "a fresh seed seeds.sh found main passing" 1 "$tmp/early.log" "fresh ones main's tip passes, failed: the change fails them"
# Main passes now: a line seeds.sh tagged is judged from the replay it kept, not replayed again.
touch "$tmp/rest-passes"
judge "a fresh seed seeds.sh found failing at main too" 0 "$tmp/tagged.log" "seed 21474836480003 fails at main's tip"
units=$runits judge "a seed of the ledger's range failing at main too" 0 "$tmp/ranged.log" "seed 32212254720003 fails at main's tip" \
	"main broke it since it last passed these seeds" "Main passed this seed before" "range 3221225472 at"
units=$runits judge "a seed of the ledger's range main passes" 1 "$tmp/rangepass.log" "main's tip passes, failed: the change fails them"
grep -v '^ok ' "$tmp/ranged.log" >"$tmp/lostrange.log"
units=$runits judge "a unit with no line beside it" 1 "$tmp/lostrange.log" "neither their ok line" "internal/core TestPoolIsFirstFit 0/1"
rm "$tmp/rest-passes"
touch "$tmp/main/fails"
: >"$tmp/args"
judge "a fresh seed main fails too" 0 "$tmp/seeds.log" "fails at main's tip $(git -C "$tmp/main" rev-parse --short=12 HEAD) too" \
	"gh issue create --title \"sweep: TestPoolIsFirstFit fails at $(git -C "$tmp/main" rev-parse --short=12 HEAD)\"" "found this on feedface" "range 2147483648 at" \
	"seed 21474836480007 fails at main's tip" "seed 21474836480011 fails at main's tip" \
	"3 of its fresh seeds fail at main's tip too; seeds 21474836480012 to 21474836549999 are left unrun"
[ "$(grep -c -- '-seeds\.first' "$tmp/args")" = 2 ] && grep -q -- '-seeds 69996 -seeds\.first 21474836480004 ' "$tmp/args" ||
	{ echo "seeds-full-due-test: seeds-fresh.sh ran other seeds after seeds main fails too: $(cat "$tmp/args")" >&2; exit 1; }
# The rest of a unit's part runs, from the seed after the old failure to the part's end: here part 0/2 of 70000.
sed 's#part 0/1 of 70000#part 0/2 of 70000#' "$tmp/seeds.log" >"$tmp/half.log"
: >"$tmp/args"
touch "$tmp/rest-passes"
units="internal/core TestPoolIsFirstFit 0/2 21474836480000 70000
internal/core TestPoolIsFirstFit 0/1" judge "the rest of a unit main fails a seed of" 0 "$tmp/half.log" \
	"its fresh seeds after 21474836480003 pass with the change"
grep -q -- '-seeds 34996 -seeds\.first 21474836480004 -seeds\.shard 0/1$' "$tmp/args" ||
	{ echo "seeds-full-due-test: seeds-fresh.sh ran other seeds than the rest of part 0/2: $(cat "$tmp/args")" >&2; exit 1; }
# Past FRESH_RERUN_SECS no rest of a unit runs, so the job stays inside its time limit.
: >"$tmp/args"
units="internal/core TestPoolIsFirstFit 0/2 21474836480000 70000
internal/core TestPoolIsFirstFit 0/1" jenv=FRESH_RERUN_SECS=0 judge "a rest past the reruns' time" 0 "$tmp/half.log" "the reruns' time ran out; seeds 21474836480004 to 21474836514999 are left unrun"
[ "$(grep -c -- '-seeds\.first' "$tmp/args")" = 0 ] ||
	{ echo "seeds-full-due-test: seeds-fresh.sh ran the rest of a unit past its reruns' time: $(cat "$tmp/args")" >&2; exit 1; }
rm "$tmp/rest-passes"
touch "$tmp/rest-crashes"
judge "the rest of a unit failing with no replay" 1 "$tmp/seeds.log" "its fresh seeds after 21474836480003 failed with no seed's replay"
rm "$tmp/rest-crashes"
# A fresh FAIL line glued to output that ended mid-line is still judged; a unit with neither its ok line nor a fresh
# FAIL line (a lost runner, or its line glued away) fails the gate; so does a sweep issue that cannot be recorded.
sed 's#^FAIL internal/core#panic: half a lineFAIL internal/core#' "$tmp/seeds.log" >"$tmp/gluedfresh.log"
judge "a fresh FAIL line glued mid-line" 0 "$tmp/gluedfresh.log" "seed 21474836480003 fails at main's tip"
grep -v '^ok ' "$tmp/seeds.log" >"$tmp/lost.log"
judge "a unit with no line" 1 "$tmp/lost.log" "neither their ok line" "internal/core TestPoolIsFirstFit 0/1"
jenv="SWEEP_FLAGS=-no-such-flag" judge "a sweep issue not recorded" 1 "$tmp/seeds.log"
{ cat "$tmp/seeds.log"; echo "FAIL internal/core TestPoolIsFirstFit over part 0/1 of 10000 seeds"; } >"$tmp/both.log"
judge "a fresh seed main fails beside a fixed seed failing" 1 "$tmp/both.log" "the change fails them"
echo "go: build failed" >"$tmp/none.log"
judge "no failing unit" 1 "$tmp/none.log" "no failing unit named"
# A fresh seed of a test main cannot run (its package is new or moved, or main's test binary takes no -seed) is the
# change's: main's replay fails without running the test, which says nothing about main. Real go, at a main that is
# an empty module, then one whose package holds the test unseeded.
mkdir -p "$tmp/gomain"
printf 'module x\n\ngo 1.21\n' >"$tmp/gomain/go.mod"
git -C "$tmp/gomain" init -q && git -C "$tmp/gomain" -c user.name=t -c user.email=t@t commit -q --allow-empty -m main
sed 's#internal/core#internal/newpkg#g' "$tmp/seeds.log" >"$tmp/new.log"
newjudge() {
	local what=$1 got rc=0
	got=$(env SWEEP_FLAGS=-dry-run GITHUB_SHA=feedface UNITS="internal/newpkg TestPoolIsFirstFit 0/1 21474836480000 70000" \
		"$root/scripts/seeds-fresh.sh" "$tmp/new.log" "$tmp/gomain" 2>&1) || rc=$?
	[ "$rc" = 1 ] && grep -qF "without failing the test" <<<"$got" ||
		{ echo "seeds-full-due-test: seeds-fresh.sh, $what: exit $rc, want 1: $got" >&2; exit 1; }
}
newjudge "a fresh seed of a package main lacks"
mkdir -p "$tmp/gomain/internal/newpkg"
printf 'package newpkg\n\nimport "testing"\n\nfunc TestPoolIsFirstFit(t *testing.T) {}\n' >"$tmp/gomain/internal/newpkg/x_test.go"
newjudge "a fresh seed of a test main runs unseeded"
# A fixed-seed failure whose FAIL line does not start a line of the log (glued to a unit's output that ended mid-line,
# or to another unit's output written at once) still fails the gate beside a fresh seed main fails too.
{ cat "$tmp/seeds.log"; printf 'panic: half a line'; echo "FAIL internal/core TestPoolIsFirstFit over part 0/1 of 10000 seeds"; } >"$tmp/glued.log"
judge "a fresh seed main fails beside a fixed seed failing mid-line" 1 "$tmp/glued.log"
# SEEDS_SCALE=m runs m times each test's count from its range's first seed: the hosted sweep's share for recent changes.
: >"$tmp/args"
env PATH="$tmp/go:$PATH" TMP="$tmp" SEEDS_RANGE=7 SEEDS_SCALE=3 JOBS=1 "$root/scripts/seeds.sh" TestPoolIsFirstFit >/dev/null
grep -q -- '-seeds 30000 -seeds\.first 70000 -seeds\.shard 0/1$' "$tmp/args" ||
	{ echo "seeds-full-due-test: SEEDS_RANGE=7 SEEDS_SCALE=3 ran other seeds: $(cat "$tmp/args")" >&2; exit 1; }
# scripts/sweep-follow.sh: the tests of the packages a commit of the last 24 hours touched, newest first, each that still
# fits in a third of the list's seconds, and the list's seconds over theirs. A copy in a throwaway repository: chunkstore
# (over a third alone) and internal/lease are touched 2 hours ago, fsclient's testdata 1 hour ago, internal/core 30
# hours ago.
mkdir -p "$tmp/follow/scripts" && cd "$tmp/follow" && git init -q
cp "$root/scripts/sweep-follow.sh" "$root/scripts/seeds.sh" "$root/scripts/seed-times.tsv" scripts/
at() { GIT_COMMITTER_DATE="$(($(date +%s) - $1 * 3600)) +0000" git -c user.name=t -c user.email=t@t commit -q --allow-empty-message -m "" -- "${@:2}"; }
touchf() { mkdir -p "$(dirname "$1")" && echo x >>"$1" && git add "$1"; }
touchf scripts/seeds.sh && at 40 scripts
touchf internal/core/pool.go && at 30 internal/core/pool.go
touchf internal/chunkstore/x.go && touchf internal/lease/lease.go && at 2 internal/chunkstore/x.go internal/lease/lease.go
touchf internal/fsclient/testdata/a && touchf docs/x.md && at 1 internal/fsclient/testdata/a docs/x.md
got=$(scripts/sweep-follow.sh)
want=$(awk 'NR == FNR { s[$1 " " $2] = $3; next } NF == 3 { t = ($1 " " $2) in s ? s[$1 " " $2] : 600; t = t > 0 ? t : 1; w += t; if ($1 ~ /^internal\/(fsclient|lease)$/) { c += t; l = l " " $2 } }
	END { print int(w / c + 0.5) l }' scripts/seed-times.tsv <(sed -n '/^tests="$/,/^"$/p' scripts/seeds.sh))
[ "$(tr ' ' '\n' <<<"$got" | sort)" = "$(tr ' ' '\n' <<<"$want" | sort)" ] && [ "${got%% *}" -ge 3 ] ||
	{ echo "seeds-full-due-test: sweep-follow.sh: \"$got\", want \"$want\"" >&2; exit 1; }
[ -z "$(FOLLOW_HOURS=0 scripts/sweep-follow.sh)" ] || { echo "seeds-full-due-test: sweep-follow.sh followed a change older than its window" >&2; exit 1; }
cd "$tmp/repo"
# seeds.sh fails, before building anything, when a test it was named would run no seed: a name matched as a pattern, or
# a list zsh passed as one argument.
named() {
	local what=$1 want=$2 got rc=0
	shift 2
	: >"$tmp/args"
	got=$(env PATH="$tmp/go:$PATH" TMP="$tmp" JOBS=1 "$root/scripts/seeds.sh" "$@" 2>&1 >/dev/null) || rc=$?
	[ "$rc" = "$want" ] || { echo "seeds-full-due-test: seeds.sh $what: exit $rc, want $want: $got" >&2; exit 1; }
	[ "$want" = 0 ] || [ ! -s "$tmp/args" ] || { echo "seeds-full-due-test: seeds.sh $what ran seeds: $(cat "$tmp/args")" >&2; exit 1; }
}
named "with a seeded test" 0 TestPoolIsFirstFit
named "with a pattern beside a seeded test" 1 TestPoolIsFirstFit 'TestNoLease.*'
named "with a test name's prefix" 1 TestPoolIs
named "with two names in one argument" 1 'TestPoolIsFirstFit TestNoLeaseOutlastsItsGrant'
named "with a test that takes no seed count" 1 TestPoolIsFirstFit TestRuleReasonsResolve
named "with an empty name" 1 ""
echo "seeds-full-due-test: ok"
