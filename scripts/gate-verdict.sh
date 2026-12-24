#!/bin/bash
# The verdict on a gate's jobs, or on its first stage's, from their results, each success, failure, cancelled or skipped:
#   JOBS='lint success false
#   seeds skipped true' scripts/gate-verdict.sh
# A line a job: its name, its result and whether its plan is empty, "true" only when the list planned for it is []. Passes when each
# job passed, or was skipped with an empty plan. GitHub also skips a job when one it needs was skipped or failed, and that must not
# read as a pass: a plan never made is no empty plan, and no line at all is no pass.
set -euo pipefail
jobs=$(grep '[^[:space:]]' <<<"${JOBS:?}")
echo "$jobs"
while read -r job result none; do
	[ "$result" = success ] || [ "$result $none" = "skipped true" ] || { echo "$job: ${result:-no result}, its plan empty: ${none:-unknown}"; exit 1; }
done <<<"$jobs"
