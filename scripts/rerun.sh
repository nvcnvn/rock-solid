#!/bin/bash
# rerun.sh <run id>: reruns the failed jobs of a GitHub run (.github/workflows/retry.yml), unless one of its attempts
#   lost data: a kill suite of scripts/posix.sh shows a loss in some of its runs only, so a pass after one clears nothing.
#   A phase that tested too little, or a machine's failure, is no loss.
# rerun.sh --losses <run id> <attempts>: prints the cases that lost data in the run's first <attempts> attempts, one a
#   line, for scripts/land.sh, which lands no commit with one.
# Losses are read from the log of the failed steps. One that cannot be read counts as neither: the exit is 1, and nothing
# is rerun. It runs with gh where that may read the repository's runs, on any machine.
set -euo pipefail
usage() { sed -n '2,/^[^#]/{/^#/p;}' "$0" >&2; exit 2; }

# losses ID ATTEMPTS: the cases of a kill suite that say that data a program was told is safe is gone or wrong. posix.sh
# prints each as it fails ("failed: ") and at its end ("FAILED: ").
losses() {
	local a try log
	for ((a = 1; a <= $2; a++)); do
		for try in 1 2 3 4 0; do
			((try)) || { echo "rerun.sh: the log of run $1, attempt $a, cannot be read" >&2; return 1; }
			! log=$(gh run view "$1" --attempt "$a" --log-failed) || break
			sleep $((try * 5))
		done
		sed -nE 's/.*(^|[[:space:]])(failed|FAILED): ((fsstress|pgbench)-kills:([a-z-]+:(commits|recovery|amcheck|tree)|late-[a-z-]+))( .*)?$/\3/p' <<<"$log"
	done | sort -u
}

case ${1:-} in
--losses) [ $# = 3 ] || usage; losses "$2" "$3" ;;
'' | -*) usage ;;
*)
	[ $# = 1 ] || usage
	lost=$(losses "$1" 1)
	[ -z "$lost" ] || { echo "rerun.sh: run $1 is not rerun, as it lost data, which a second run may not show: $(paste -s -d' ' - <<<"$lost")"; exit 0; }
	gh run rerun "$1" --failed
	;;
esac
