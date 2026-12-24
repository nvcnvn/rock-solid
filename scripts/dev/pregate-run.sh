#!/bin/bash
# pregate-run.sh: sourced by pregate.sh, runs the checks in $t/runs (name, estimate, command, ids; tab
# separated) at once, then prints the table and records the passes in $ledger. Every check gets a row whatever became of
# the others: one that exits 255, boxrun's lost or unreachable runner, or dies before writing its .rc is "lost, not run",
# records no pass, and makes the exit 1. Each run's logs are a directory of its own under $logs, kept a week, as two runs of
# one branch may overlap. Test: pregate-selftest.sh.
# shellcheck disable=SC2154 # pregate.sh sets t, head and ledger, and branch, full, est, whole and walls, where the minutes go
find "$logs" -mindepth 1 -maxdepth 1 -mtime +7 -exec rm -rf {} +
logs=$(mktemp -d "$logs/$(date +%m%d-%H%M%S)-XXXXXX")
start=$SECONDS
checks=()
while IFS=$'\t' read -r name _ cmd ids; do
	(
		s=$SECONDS
		rc=0
		bash -c "$cmd" >"$logs/$name.log" 2>&1 </dev/null || rc=$?
		echo "$rc $((SECONDS - s))" >"$logs/$name.rc"
	) &
	checks+=($!)
done <"$t/runs"
# By name: a bare wait of bash 5 also waits for the log's tee (dev_keep_log), which ends after this script.
wait "${checks[@]}" || true

# One check's odd log must not cost the others their rows.
set +e
now=$(date +%s)
record() { printf '%s\t%s\t%s\n' "$1" "$head" "$now" >>"$ledger"; }
fail=0
printf '%-18s %-8s %6s  %s\n' check where seconds result
while IFS=$'\t' read -r name _ cmd ids; do
	rc=255 secs='?'
	[ ! -s "$logs/$name.rc" ] || read -r rc secs <"$logs/$name.rc"
	log=$logs/$name.log
	where=$(sed -nE 's/^boxrun: ([a-z0-9-]+) \(.*/\1/p; s/^tryrun: run [0-9]+ on .* on ([a-z0-9-]+):.*/\1/p' "$log" | tail -1)
	# The kernel suite's exit code came through a pipe of its own, ssh and boxrun, and once through a grep that dropped the log: the log is the verdict. Each of its
	# test programs ends with PASS; a run whose log neither says so nor names a failure did not run.
	if [ "$name" = kernel ]; then
		n=$(grep -c '^PASS$' "$log") of=$(grep -c '^go test -c ' scripts/fuse-review.sh)
		if grep -qE '^(--- FAIL|FAIL$|panic: |fuse-review: )' "$log"; then
			[ "$rc" != 0 ] || rc=1
		elif [ "$rc" != 0 ] || [ "$n" -lt "$of" ] || [ "$of" = 0 ]; then
			fail=1 why=$(grep -E '^(boxrun|kernel): ' "$log" | tail -1)
			[ "$n" = 0 ] && [ "$rc" != 0 ] && [ -n "$why" ] || why="its log ends after $n of $of test programs (exit $rc)"
			printf 'kernel-not-run\t%s\t%s\t%s\n' "$head" "$now" "$why" >>"$ledger"
			printf '%-18s %-8s %6s  %s\n' "$name" "${where:-?}" "$secs" "NOT RUN: $why; $log"
			continue
		fi
	fi
	[ "$name" != lint ] || where=${dev_cloud:+local} where=${where:-mac}
	if [ "$rc" = 255 ]; then
		fail=1
		printf '%-18s %-8s %6s  %s\n' "$name" "${where:-?}" "$secs" "lost, not run: $cmd; $log"
		continue
	fi
	if [ "$rc" = 0 ]; then
		tr '|' '\n' <<<"$ids"
	else
		case $name in
		# A package can pass go test and fail, or never reach, gate-test.sh's race or crash run of it; a plain go test has none.
		test-*) if [[ $cmd == *" go test "* ]] || grep -q '^gate-test: every run ended$' "$log"; then sed "s|$(go list -m)/|./|" "$log" | awk '$1 == "ok" { ok[$2] } $1 == "FAIL" { bad[$2] } END { for (p in ok) if (p ~ /^\.\// && !(p in bad)) print "test " p }'; fi ;;
		seeds-*) r=${cmd#*SEEDS_RANGE=}; sed -n "s/^ok \([^ ]*\) \([^:]*\):.*/seed \1 \2 ${r%% *}/p" "$log" ;;
		models-*) sed -n 's/^ok   \([^ :]*\): .*/model \1/p' "$log" ;;
		esac
	fi | sort -u | while read -r id; do record "$id"; done
	if [ "$rc" = 0 ]; then
		result=ok
		[ "$where" != local ] || [ -n "${dev_cloud:-}" ] || result="ok on macOS, where Linux-only tests skip"
	else
		fail=1
		case $name in
		test-*) replay=$(awk '/^--- FAIL: / { t[++n] = $3 } /^FAIL\t/ { p = $2 } END { s = ""; for (i = 1; i <= n; i++) s = s (i > 1 ? "|" : "") t[i]
				if (p != "") print "go test -count=1 -run '\''^(" s ")$'\'' " p }' "$log" | sed "s| $(go list -m)/| ./|") ;;
		*) replay=$(grep -m 3 -E 'FAIL|replay|scripts/(seeds|conform|models)\.sh ' "$log" | paste -s -d';' -) ;;
		esac
		result="FAIL ${replay:-see the log}; $log"
	fi
	printf '%-18s %-8s %6s  %s\n' "$name" "${where:-?}" "$secs" "$result"
done <"$t/runs"
[ -z "${whole:-}" ] || [ $fail = 1 ] || record full
echo "wall $((SECONDS - start)) s; passes recorded in $ledger"
[ -z "${walls:-}" ] || printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$(date +%FT%T)" "$branch" "${head:0:9}" "${full:+full}" $(((SECONDS - start + 30) / 60)) "$est" $fail >>"$walls"
[ -z "${gate_only:-}" ] || echo "$gate_only"
exit $fail
