#!/bin/bash
# Splits the passes in LOG, an output of scripts/models.sh ci, into pass/0/result, pass/1/result..., the line of each
# CONFIG in turn that passed, for the gate's and try's cache entries, one a configuration:
#   scripts/models.sh ci epoch | tee models.log; scripts/model-passes.sh models.log epoch/ci.cfg epoch/ci-two.cfg
# With no CONFIG, each that LOG says passed, in its order. A configuration that did not pass has no directory. The result
# lines also go to GITHUB_STEP_SUMMARY.
set -euo pipefail
log=${1:?usage: $0 LOG [CONFIG...]}
shift
[ -e "$log" ] || { echo "model-passes: no $log: no configuration was checked" >&2; exit 0; }
grep -E '^(ok|FAIL) ' "$log" >>"${GITHUB_STEP_SUMMARY:-/dev/null}" || true
# shellcheck disable=SC2046 # A configuration's path has no space.
[ $# -gt 0 ] || set -- $(sed -n 's/^ok   \([^ :]*\): .*/\1/p' "$log")
i=0
for c; do
	mkdir -p "pass/$i"
	grep "^ok   $c: " "$log" >"pass/$i/result" || rm -r "pass/$i"
	i=$((i + 1))
done
