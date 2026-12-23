#!/bin/bash
# Runs the unmount review's real-mount test as root on a hosted runner.
set -uo pipefail
cd "$(dirname "$0")/.."
uname -r
work=$(mktemp -d "$HOME/fuse.XXXXXX")
go test -c -o "$work/cmd.test" ./cmd/rock-solid || exit 1
rc=0
for t in TestWhatAPodWroteLastIsSeenAfterItsVolumeIsUnmounted TestAStuckPurgeBehindReleasesStopsNoOtherFile; do
	(cd "$work" && sudo env CI=true RS_FUSE_DIR="$work" RS_URING_DIR="$work" "$work/cmd.test" -test.run "^$t\$" -test.count=1 -test.v -test.timeout 12m) || rc=1
done
exit $rc
