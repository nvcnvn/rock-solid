#!/bin/bash
# The gate's verdict from its jobs' results, each success, failure, cancelled or skipped, and what was planned for each:
#   RESULTS="success success skipped" LINT=success CODE=true TEST=success TESTS='["rest"]' SEEDS=success UNITS='[{}]' \
#     CONFORM=skipped CONFORMS=false MODELS=skipped PLANNED='[]' scripts/gate-verdict.sh
# Passes when every result is success or skipped, lint passed, and each other job did unless the plan had none of it: TESTS,
# UNITS and PLANNED, the matrices of test, seeds and models, are [], CODE is false (no test or seeds planned at all), or
# CONFORMS is false. GitHub also skips a job when one it needs was skipped, and that must not read as a pass; an empty value,
# a plan never made, excuses nothing.
set -euo pipefail
echo "${RESULTS:?}"
for r in $RESULTS; do
	[ "$r" = success ] || [ "$r" = skipped ] || exit 1
done
# ran JOB RESULT PLAN NONE: JOB passed, or PLAN is NONE.
ran() { [ "$2" = success ] || [ "$3" = "$4" ] || { echo "$1: ${2:-no result} with ${3:-no plan} planned"; exit 1; }; }
[ "${LINT:-}" = success ] || { echo "lint: ${LINT:-}"; exit 1; }
if [ "${CODE:-}" != false ]; then
	ran test "${TEST:-}" "${TESTS:-}" "[]"
	ran seeds "${SEEDS:-}" "${UNITS:-}" "[]"
fi
ran conform "${CONFORM:-}" "${CONFORMS:-}" false
ran models "${MODELS:-}" "${PLANNED:-}" "[]"
