#!/bin/bash
# One chunk of the fleet (tools/fleet) on a host, run from the worktree of the commit it sweeps:
# scripts/sweep-part.sh over the fleet's part of a range, into out, under the host's cap (~/runs/capped)
# or the Mac's resource ledger. Started detached; out/pid is the part's process group, which the fleet
# kills to give the host back, and out/exit its status once it ends.
#   fleet-chunk.sh out seeds-range shard shards jobs mem-gb
set -u
out=$1
export OUT=$out SEEDS_RANGE=$2 SHARD=$3 SHARDS=$4 JOBS=$5 CPUS=$5 GOMAXPROCS=$5
[ "${FLEET_WRAPPED:-}" ] || {
	export FLEET_WRAPPED=1
	if [ -x ~/runs/capped ]; then
		~/runs/capped "$0" "$@"
	elif [ -x ~/.claude/bin/res ]; then
		~/.claude/bin/res run --cpu "$5" --mem "$6" --name "rock-solid fleet: range $2 part $3/$4" -- "$0" "$@"
	else
		"$0" "$@"
	fi
	echo $? >"$out/exit"
	exit
}
set -m
scripts/sweep-part.sh >/dev/null &
echo $! >"$out/pid"
wait $!
