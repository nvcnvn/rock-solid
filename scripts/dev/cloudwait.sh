#!/bin/bash
# cloudwait.sh: waits, 5 hours at most, for the next final report of a cloud session, and takes in every one it finds (lane.py reports). Run it in
# the background, and again after each. A session pushes a first report that starts with RUNNING as a sign of life: that one is passed over.
here=$(cd "$(dirname "$0")" && pwd)
. "$here/env.sh"
for _ in $(seq 200); do
	said=$("$here/lane.py" reports) && [ -n "$said" ] && { echo "$said"; exit 0; }
	sleep 90
done
echo "cloudwait: no new report in 5 hours"
