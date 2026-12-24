#!/bin/bash
# Judges a gate seeds job whose scripts/seeds.sh failed (gate.yml), from its output LOG, its UNITS and a
# checkout of main's tip at MAIN:
#   UNITS=... scripts/seeds-fresh.sh LOG MAIN
# The gate runs only ranges main passed; units of fresh seeds, which its plan had until scripts/dev/round.sh took them over, are still judged.
# A fresh seed that failed (the FAIL line of a unit given a first seed and a count, which names its replay)
# is replayed once at MAIN: failing the test there too (its "--- FAIL" line), it is a bug main already has,
# so a sweep issue is opened or commented (tools/sweep record, the change in its note) and the rest of the
# unit's seeds run, judged the same way, until 3 of them failed at MAIN or 25 minutes passed (FRESH_RERUN_SECS), so the
# job stays inside gate.yml's 60-minute limit; passing there, or ending without
# failing the test (a package or seed flag main lacks, a timeout, a build error), the change broke it.
# A fresh seed scripts/seeds.sh already found main's tip passing (FRESH_MAIN) fails as a fixed seed's failure does;
# one it found failing there too is judged from that replay's output, kept at MAIN, instead of replaying it again.
# A seed of a range main passed before (a unit given a range; its FAIL line names its replay too) is judged the same way: failing at MAIN, main broke
# it since. Those seeds are the gate's only seeded check of a package the change reaches and does not touch, so when any of them is left unrun
# (by the 3 or the 25 minutes above) the gate fails, and says to fix main first. Exits 0 only when every failure was such a seed or a fresh one, failing on main too: any other FAIL line, a unit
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
fresh='FAIL [^ ]+ [^ ]+ over part [0-9]+/[0-9]+ of [0-9]+( fresh)? seeds from [0-9]+: go test .*'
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
		{ [ -n "$first" ] && grep -qF "FAIL $pkg $test over part $part of $n$kind seeds from $first: go test " "$log"; } ||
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
# kinds: what each queued line's seeds are to the change, "fresh" or "main's" (of a range main passed), which the reruns of a unit's rest keep.
queue=() olds=() kinds=()
while read -r line; do
	queue+=("$line") olds+=(0)
	if [[ $line == *" fresh seeds from "* ]]; then kinds+=(fresh); else kinds+=("main's"); fi
done <<<"$fails"
status=0
for ((i = 0; i < ${#queue[@]}; i++)); do
	line=${queue[i]}
	kind=${kinds[i]}
	whose="a bug main has, not the change's" found="A gate's fresh seeds found this" its="its fresh seeds"
	[ "$kind" = fresh ] || whose="main broke it since it last passed these seeds, not the change" \
		found="Main passed this seed before; a gate found it failing" its="the seeds main passed before"
	read -r _ pkg test _ _ part _ n _ _ first _ <<<"${line/ fresh seeds/ seeds}"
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
	say "$test seed $seed fails at main's tip ${tip:0:12} too: $whose; a sweep issue tracks it"
	count=$(awk -v p="$pkg" -v t="$test" '$1 == p && $2 == t { print $3 }' <<<"$list")
	mkdir "$tmp/gate-fresh-$i"
	{ cat "$tmp/out"; echo "FAIL $pkg $test over 1 seeds"; } >"$tmp/gate-fresh-$i/seeds.log"
	echo "0 1 1" >"$tmp/gate-fresh-$i/meta"
	go run ./tools/sweep record ${SWEEP_FLAGS:-} -ledger "$tmp/ledger.tsv" -commit "$tip" -range $((first / count)) -jobs 1 \
		-run "${GITHUB_SERVER_URL:-}/${GITHUB_REPOSITORY:-}/actions/runs/${GITHUB_RUN_ID:-}" \
		-note "$found on ${GITHUB_SHA:-$(git rev-parse HEAD)}, and the seed fails at main's tip too: the gate did not blame the change for it." \
		"$tmp/gate-fresh-$i" </dev/null || status=1
	old=$((olds[i] + 1))
	end=$((first + n * (${part%/*} + 1) / ${part#*/}))
	[ $((seed + 1)) -lt "$end" ] || continue
	stopped=
	if [ "$old" -ge 3 ]; then
		stopped="$old of $its fail at main's tip too"
	elif [ "$(date +%s)" -ge "$deadline" ]; then
		stopped="the reruns' time ran out"
	fi
	if [ -n "$stopped" ]; then
		say "$test: $stopped; seeds $((seed + 1)) to $((end - 1)) are left unrun"
		if [ "$kind" != fresh ]; then
			say "$test: nothing else checks the change on those seeds, so the gate fails. Main's bug comes first: fix it there (the sweep issue of seed $seed), rebase onto the fix and gate again"
			status=1
		fi
		continue
	fi
	if UNITS="$pkg $test 0/1 $((seed + 1)) $((end - seed - 1))" scripts/seeds.sh </dev/null >"$tmp/more" 2>&1; then
		say "$test: $its after $seed pass with the change"
		continue
	fi
	more=$(grep -oE "$fresh" "$tmp/more" | head -1 || true)
	if [ -z "$more" ]; then
		say "$test: $its after $seed failed with no seed's replay: the change fails them"
		tail -5 "$tmp/more" | tee -a "$summary"
		status=1
		continue
	fi
	queue+=("$more") olds+=("$old") kinds+=("$kind")
done
exit $status
