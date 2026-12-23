#!/bin/bash
# bed.sh DEV: what the repros source: lane-testbed.sh of the checkout at $DEV with a second clone as the cloud's machine.
set -uo pipefail
DEV=${DEV:-$(cd "$(dirname "$0")/../../scripts/dev" && pwd)}
BASH_ARGV0=$DEV/repro # the testbed copies the folder of $0
export RS_DEV_CLOUD=
. "$DEV/lane-testbed.sh"
shipping
git clone -q "$T/origin.git" "$T/cloud"
c() { git -C "$T/cloud" "$@"; }
session() { c fetch -q origin; c switch -q -c "cloud/$1" "$2"; }
wrote() { mkdir -p "$(dirname "$T/cloud/$1")"; echo "$2" >"$T/cloud/$1"; c add -A; c commit -qm "$1: $2"; c push -q origin HEAD; }
log() { r log --format=%s "$1" | tr '\n' '|'; }
say() { printf '%s\n' "$out" | sed 's/^/    /'; }
