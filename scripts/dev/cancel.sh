#!/bin/bash
# cancel.sh <run id> <why>: cancels a run by hand and logs it in runs/cancelled.log (time, who, run, workflow, branch,
# why), as the tools' own cancels are; ci-supply.py's ADVICE names it. Use it rather than a bare gh run cancel.
set -u
[ $# -eq 2 ] && [ -n "$2" ] || { echo "usage: $0 <run id> <why>" >&2; exit 2; }
. "$(dirname "$0")/ghrun.sh"
prog="cancel(${CANCEL_BY:-coordinator})"
read -r wf br < <(gh run view "$1" --json workflowName,headBranch,displayTitle -q '.workflowName as $w | .displayTitle as $t |
	"\($w) \(if .headBranch == "main" and ($t | startswith($w + " ")) then ($t | split(" ")[1]) else .headBranch end)"') ||
	{ echo "$prog: run $1 is unreadable" >&2; exit 1; }
ghrun_cancel "$1" "$wf" "$br" "$2"
