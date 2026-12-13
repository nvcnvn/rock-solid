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
# seeds-main.yml's full run is the gate's seeds: each test's own first seed onward (36 tests start at 1, one at 8, one
# at 11), which the gate's units run (seeds.sh UNITS passes no -seeds.first). A fake go builds test binaries that log
# their arguments.
mkdir "$tmp/go"
cat >"$tmp/go/go" <<'GO'
#!/bin/bash
[ "$1 $2 $3" = "test -c -o" ] || exit 0
printf '#!/bin/bash\necho "$@" >>"$TMP/args"\n' >"$4"
chmod +x "$4"
GO
chmod +x "$tmp/go/go"
range=$(sed -n 's/^ *SEEDS_RANGE: *//p' "$root/.github/workflows/seeds-main.yml")
env PATH="$tmp/go:$PATH" TMP="$tmp" ${range:+SEEDS_RANGE=$range} SHARD=0 SHARDS=6 JOBS=1 "$root/scripts/seeds.sh" TestPoolIsFirstFit >/dev/null
! grep -q -- '-seeds\.first' "$tmp/args" ||
	{ echo "seeds-full-due-test: seeds-main.yml starts every test at another seed than the gate's: $(cat "$tmp/args")" >&2; exit 1; }
# A unit with a fourth word runs that range's seeds, as SEEDS_RANGE has them.
: >"$tmp/args"
env PATH="$tmp/go:$PATH" TMP="$tmp" JOBS=1 UNITS="internal/core TestPoolIsFirstFit 1/2 3" "$root/scripts/seeds.sh" >/dev/null
grep -q -- '-seeds 10000 -seeds\.first 30000 -seeds\.shard 1/2$' "$tmp/args" ||
	{ echo "seeds-full-due-test: a unit of range 3 ran other seeds: $(cat "$tmp/args")" >&2; exit 1; }
# A unit with a fourth and fifth word runs that many seeds from that seed: a gate's fresh seeds.
: >"$tmp/args"
env PATH="$tmp/go:$PATH" TMP="$tmp" JOBS=1 UNITS="internal/core TestPoolIsFirstFit 0/4 21474836480000 70000" "$root/scripts/seeds.sh" >/dev/null
grep -q -- '-seeds 70000 -seeds\.first 21474836480000 -seeds\.shard 0/4$' "$tmp/args" ||
	{ echo "seeds-full-due-test: a unit of 70000 seeds from 21474836480000 ran other seeds: $(cat "$tmp/args")" >&2; exit 1; }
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
