#!/bin/bash
# home-cluster.sh check|run|status|down: a rock-solid cluster of three machines at home, or of three
# nodes on one, under load and trouble for a while, started by hand (docs/design/testing-clusters.md).
# What to do on each laptop before a run, and how to undo it: docs/design/testing-home-cluster.md, "Before a run".
#   check            what each machine can do and lacks; changes nothing
#   run short        30 minutes: every machine's mounts read and write the same files in turns, one storage
#                    node is killed, the longest stall is measured, then every check
#   run night        8 hours: that, with SQLite, git clones and builds, rsync and many small files on every
#                    mount, and a fault every 10 to 20 minutes: a daemon killed, a machine cut off or paused, a
#                    slow disk, each kind on each machine before one comes twice
#   status           where the newest run stands; says so when it died without a verdict
#   down             ends a run early, with its checks; removes what a failed or lost run left on the machines, its
#                    logs fetched first. A machine whose logs do not come keeps them, but for down --wipe
# Options: --hosts "rs-ci lap lap2" (names of scripts/dev/machines, or "local local local": three nodes in
# network namespaces of this Linux machine, which needs sudo without a password), --minutes N, --seed N (the
# faults' schedule, printed), --faults kind,kind, --every 10-20 (minutes), --cpu and --mem (each machine's cap
# and its booking in its ledger, 2 and 3 GB), --disk-gb N, --spare-gb N (free disk wanted beside that and the 5 GB,
# on Windows' disk 15, that always stay free: 7), --by HH:MM (the latest end: a run that cannot end by then does not
# start; night's is 07:00 where laptops take part), --wipe (a failed run leaves nothing either).
#
# A run ends by itself with one screen: PASSED (exit 0), FAILED (1) or INCOMPLETE (3: what was not seen is
# named: a load ended early, no planned fault, a machine away over 10 minutes, a load that did nothing, a log that
# did not come). An error counts as a failure unless a fault hit the mount it came from; wrong bytes always do.
# Everything on a machine lives in ~/rs-home-cluster, in one capped systemd scope and mount namespace; this
# side keeps logs, histories and the verdict under ~/.cache/rock-solid/home-cluster (RS_HOME_BASE).
# The machines talk through ssh tunnels of the one the script runs on, so none needs a port opened.
set -euo pipefail
cd "$(dirname "$0")/.."
awake=()
[ "$(uname)" != Darwin ] || awake=(caffeinate -i)
exec ${awake[@]+"${awake[@]}"} python3 scripts/home-cluster.py "$@"
