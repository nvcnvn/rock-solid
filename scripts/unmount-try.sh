#!/bin/bash
# Runs the unmount review's real-mount test as root on a hosted runner.
set -uo pipefail
cd "$(dirname "$0")/.."
uname -r
work=$(mktemp -d "$HOME/fuse.XXXXXX")
go test -c -o "$work/cmd.test" ./cmd/rock-solid || exit 1
(cd "$work" && sudo env CI=true RS_FUSE_DIR="$work" RS_URING_DIR="$work" "$work/cmd.test" -test.run '^TestWhatAPodWroteLastIsSeenAfterItsVolumeIsUnmounted$' -test.count=1 -test.v -test.timeout 15m)
