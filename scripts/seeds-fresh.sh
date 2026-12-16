#!/bin/bash
# Judges a gate seeds job whose scripts/seeds.sh failed (gate.yml), from its output LOG, its UNITS and a
# checkout of main's tip at MAIN:
#   UNITS=... scripts/seeds-fresh.sh LOG MAIN
# A fresh seed that failed (the FAIL line of a unit given a first seed and a count, which names its replay)
# is replayed once at MAIN: failing the test there too (its "--- FAIL" line), it is a bug main already has,
# so a sweep issue is opened or commented (tools/sweep record, the change in its note) and the rest of the
# unit's seeds run, judged the same way, until 3 of them failed at MAIN or 25 minutes passed (FRESH_RERUN_SECS), so the
# job stays inside gate.yml's 60-minute limit; passing there, or ending without
# failing the test (a package or seed flag main lacks, a timeout, a build error), the change broke it.
# A fresh seed scripts/seeds.sh already found main's tip passing (FRESH_MAIN) fails as a fixed seed's failure does;
# one it found failing there too is judged from that replay's output, kept at MAIN, instead of replaying it again.
# Exits 0 only when every failure was a fresh seed that fails on main too: any other FAIL line, a unit
# with neither its ok line nor its fresh FAIL line (a lost runner, lines lost under xargs), or no failure
# named (a build break), fails. Writes what it decided to GITHUB_STEP_SUMMARY. SWEEP_FLAGS adds flags to
# tools/sweep record (-dry-run prints the issue instead).
set -euo pipefail
log=$1 main=$2
units=${UNITS:?UNITS names the units the seeds job ran}
cd "$(dirname "$0")/.."
summary=${GITHUB_STEP_SUMMARY:-/dev/null}
say() { echo "$1" | tee -a "$summary"; }
deadline=$(($(date +%s) + ${FRESH_RERUN_SECS:-1500}))
fresh='FAIL [^ ]+ [^ ]+ over part [0-9]+/[0-9]+ of [0-9]+ fresh seeds from [0-9]+: go test .*'
fails=$(grep -oE 'FAIL [^ ]+ [^ ]+ over part [0-9]+/[0-9]+ of .*' "$log" || true)
[ -n "$fails" ] || { say "seeds failed with no failing unit named: a build break or a lost runner fails the gate"; exit 1; }
if grep -vxE "$fresh" <<<"$fails" >/dev/null; then
	say "seeds the gate runs on every commit, or fresh ones main's tip passes, failed: the change fails them"
	grep -vxE "$fresh" <<<"$fails" | tee -a "$summary"
	exit 1
fi
list=$(sed -n '/^tests="$/,/^"$/p' scripts/seeds.sh)
lost=
while read -r pkg test part a b; do
	n=$(awk -v p="$pkg" -v t="$test" '$1 == p && $2 == t { print $3 }' <<<"$list")
	first= kind=
	if [ -n "$b" ]; then
		first=$a n=$b kind=" fresh"
	elif [ -n "$a" ]; then
		first=$((a * ${n:-0}))
	fi
	grep -qF "ok $pkg $test: part $part of $n$kind seeds${first:+ from $first} in " "$log" ||
		{ [ -n "$kind" ] && grep -qF "FAIL $pkg $test over part $part of $n fresh seeds from $first: go test " "$log"; } ||
		lost+="$pkg $test $part $a $b"$'\n'
done < <(grep . <<<"$units")
if [ -n "$lost" ]; then
	say "units with neither their ok line nor a fresh seed's failure: their test failed, their runner was lost or their lines were lost; the change fails them"
	printf '%s' "$lost" | tee -a "$summary"
	exit 1
fi
tip=$(git -C "$main" rev-parse HEAD)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
queue=() olds=()
while read -r line; do queue+=("$line") olds+=(0); done <<<"$fails"
status=0
for ((i = 0; i < ${#queue[@]}; i++)); do
	line=${queue[i]}
	read -r _ pkg test _ _ part _ n _ _ _ first _ <<<"$line"
	first=${first%:}
	replay=${line#*: }
	tagged=
	[[ $replay != *", fails at main's tip too" ]] || tagged=1 replay=${replay%, fails at main\'s tip too}
	seed=$(grep -oE -- '-seed [0-9]+' <<<"$replay" | cut -d' ' -f2)
	rc=0
	if [ -n "$tagged" ] && cp "$main/fresh-$test-$seed.log" "$tmp/out" 2>/dev/null; then
		rc=1
	else
		(cd "$main" && eval "$replay") </dev/null >"$tmp/out" 2>&1 || rc=$?
	fi
	if [ "$rc" = 0 ]; then
		say "$test seed $seed fails with the change and passes at main's tip ${tip:0:12}: the change broke it. Replay: $replay"
		status=1
		continue
	fi
	if ! grep -qF -- "--- FAIL: $test" "$tmp/out"; then
		say "$test seed $seed fails with the change, and its replay at main's tip ${tip:0:12} exits $rc without failing the test: the change's. Replay: $replay"
		tail -5 "$tmp/out" | tee -a "$summary"
		status=1
		continue
	fi
	say "$test seed $seed fails at main's tip ${tip:0:12} too: a bug main has, not the change's; a sweep issue tracks it"
	count=$(awk -v p="$pkg" -v t="$test" '$1 == p && $2 == t { print $3 }' <<<"$list")
	mkdir "$tmp/gate-fresh-$i"
	{ cat "$tmp/out"; echo "FAIL $pkg $test over 1 seeds"; } >"$tmp/gate-fresh-$i/seeds.log"
	echo "0 1 1" >"$tmp/gate-fresh-$i/meta"
	go run ./tools/sweep record ${SWEEP_FLAGS:-} -ledger "$tmp/ledger.tsv" -commit "$tip" -range $((first / count)) -jobs 1 \
		-run "${GITHUB_SERVER_URL:-}/${GITHUB_REPOSITORY:-}/actions/runs/${GITHUB_RUN_ID:-}" \
		-note "A gate's fresh seeds found this on ${GITHUB_SHA:-$(git rev-parse HEAD)}, and the seed fails at main's tip too: the gate passed over it." \
		"$tmp/gate-fresh-$i" </dev/null || status=1
	old=$((olds[i] + 1))
	end=$((first + n * (${part%/*} + 1) / ${part#*/}))
	if [ "$old" -ge 3 ]; then
		say "$test: $old of its fresh seeds fail at main's tip too; seeds $((seed + 1)) to $((end - 1)) are left unrun and the unit counts as judged"
		continue
	fi
	[ $((seed + 1)) -lt "$end" ] || continue
	if [ "$(date +%s)" -ge "$deadline" ]; then
		say "$test: seeds $((seed + 1)) to $((end - 1)) are left unrun: the reruns' time ran out"
		continue
	fi
	if UNITS="$pkg $test 0/1 $((seed + 1)) $((end - seed - 1))" scripts/seeds.sh </dev/null >"$tmp/more" 2>&1; then
		say "$test: its fresh seeds after $seed pass with the change"
		continue
	fi
	more=$(grep -oE "$fresh" "$tmp/more" | head -1 || true)
	if [ -z "$more" ]; then
		say "$test: its fresh seeds after $seed failed with no seed's replay: the change fails them"
		tail -5 "$tmp/more" | tee -a "$summary"
		status=1
		continue
	fi
	queue+=("$more") olds+=("$old")
done
exit $status
