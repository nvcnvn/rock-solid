#!/bin/bash
# One chunk of the fleet (tools/fleet) on a host, run from the worktree of the commit it runs at: the
# command, a part of a seed sweep (scripts/sweep-part.sh) or of a spec mutation run
# (scripts/mutate-part.sh), writing into out, under the host's cap (~/runs/capped) or the Mac's
# resource ledger. Started detached; out/pid is the command's process group, which the fleet kills to
# give the host back, and out/exit its status once it ends.
#   fleet-chunk.sh out cpus mem-gb name command...
set -u
out=$1
export OUT=$out CPUS=$2 GOMAXPROCS=$2
[ "${FLEET_WRAPPED:-}" ] || {
	export FLEET_WRAPPED=1
	if [ -x ~/runs/capped ]; then
		~/runs/capped "$0" "$@"
	elif [ -x ~/.claude/bin/res ]; then
		~/.claude/bin/res run --cpu "$2" --mem "$3" --name "rock-solid fleet: $4" -- "$0" "$@"
	else
		"$0" "$@"
	fi
	echo $? >"$out/exit"
	exit
}
shift 4
set -m
"$@" >/dev/null &
echo $! >"$out/pid"
wait $!
