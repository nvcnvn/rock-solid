#!/bin/bash
# One job of the conformance check, scripts/conform.sh with the seeds and limits the gate, the nightly run or the exploring
# one gives it (conform.yml, and pregate.sh, an agent's checks before review):
#   scripts/conform-part.sh gate sweep scripted        the scripted traces, which take no seed
#   scripts/conform-part.sh gate sweep 0-12            the seeded ones on seeds 0 to 12; the gate runs 0 to 39 in parts,
#                                                      each ending at its first failure (FAIL_FAST)
#   scripts/conform-part.sh gate plants rest1          a part of the plants (slow, rest1, rest2, resend) on seeds 0 to 9
#   scripts/conform-part.sh nightly sweep [FIRST]      300 seeds from FIRST (default 0, the window conform.sh's expected lists)
#   scripts/conform-part.sh nightly plants             every plant on seeds 0 to 39
#   scripts/conform-part.sh explore sweep              300 fresh seeds past the nightly's, a window the day's date picks
#   scripts/conform-part.sh failures                   from the conform.log such a run leaves, however it ended, writes
#                                                      failures.txt: each failure with its next line (the step no state
#                                                      could take, or TLC's error), and each plant's trace that passed
#                                                      or gave no verdict
# GITHUB_STEP_SUMMARY, if set, gets what did not pass.
# For the machine: JOBS traces at once (default 4, of 2 GB of heap), TLC_SECONDS for each (default 2400), DEADLINE seconds in
# all (default 19200).
set -euo pipefail
cd "$(dirname "$0")/.."
usage="usage: $0 gate|nightly|explore sweep|plants [part or first seed] | failures"
if [ "${1:-}" = failures ]; then
	grep -E -A1 '^(FAIL|ERROR|expected failure|listed as expected)|: (PASSED|NO VERDICT),' conform.log >failures.txt 2>/dev/null || true
	exit 0
fi
run=${1:?$usage} mode=${2:?$usage} part=${3:-}
summary=${GITHUB_STEP_SUMMARY:-/dev/null}
# The SYS-2 runs a trace about half as fast as the M4 Pro, and a trace that passes in 1,200 s there gets 40 minutes here:
# seed 391795 passes in 549 s on the M4 Pro and gave no verdict in 20 minutes. Its two runners share one slice of 10 threads
# and 20 GB, and a gate's jobs can run beside a nightly's, so each runs 4 traces of 2 GB heap: at 6 each, a gate's traces
# beside a nightly ran 4.5 times slower and missed this limit.
# DEADLINE is 320 minutes, inside the jobs' timeout of 340: a run slowed by traces that give no verdict still prints every
# line before the job ends.
export JOBS=${JOBS:-4} TLC_SECONDS=${TLC_SECONDS:-2400} DEADLINE=${DEADLINE:-19200}
seeded='^TestPeeringKeepsAcknowledgedWritesAcrossPrimaries$|^TestConformResendSeeds$|^TestConformReplacementSeeds$|^TestConformLease$|^TestConformRecall|^TestConformPurge'

case $run:$mode:$part in
gate:sweep:scripted) first=0 count=1 RUN='^TestConformSc' ;;
gate:sweep:[0-9]*-[0-9]*)
	# Go's regexp has no lookahead, so the pattern spells out "TestConform but not TestConformSc".
	first=${part%-*} count=$((${part#*-} - ${part%-*} + 1)) RUN="^TestConform([^S]|S[^c])|$seeded" ;;
# The nightly sweep's 300 seeds, about 5,100 traces, took 4 h 31 m and 5 h 09 m on the SYS-2 (12-27, 12-29) at 4 traces at once, near
# DEADLINE, an hour of it go test's one process of the mounts' runs, which conform.sh splits since. It checks the same window every
# night, so its failures are the ones conform.sh lists in expected and any other is a regression.
nightly:sweep:*) first=${part:-0} count=300 RUN=$seeded ;;
explore:sweep:) count=300 first=$(($(date -u +%s) / 86400 % 2000 * 300 + 300)) RUN=$seeded ;;
# Plants run from seed 0: conform.sh fails a caught plant that fires on none of seeds 0 to 39, the nightly run's 40, which
# took 2 h 23 m to 4 h 04 m on the SYS-2 (12-01 to 12-08). The gate's 10 take about a quarter of that; every caught plant is
# rejected on one of them, and one that stops firing there gives no evidence instead of failing until that night.
gate:plants:?*) first=0 count=10 RUN=$seeded ;;
nightly:plants:) first=0 count=40 RUN=$seeded ;;
*) echo "$usage" >&2; exit 2 ;;
esac
export FIRST=$first COUNT=$count RUN

if [ "$mode" = plants ]; then
	echo "Plants ${part:-all} on seeds $FIRST to $((FIRST + COUNT - 1))" | tee -a "$summary"
	scripts/conform.sh plants $part 2>&1 | tee conform.log | tee -a "$summary"
	exit
fi
[ "$run" != gate ] || export FAIL_FAST=1
replay="FIRST=<seed> COUNT=1"
[ "$FIRST" != 0 ] || replay="SEED=<seed>"
echo "Seeds $FIRST to $((FIRST + COUNT - 1)); replay one: RUN='$RUN' $replay scripts/conform.sh" | tee -a "$summary"
status=0
scripts/conform.sh >conform.log 2>&1 || status=$?
cat conform.log
grep -v '^ok' conform.log >>"$summary" || true
exit $status
