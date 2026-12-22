#!/bin/bash
# Scratch, never merged: posix.sh's suites on a hosted runner as the parity job sets it up.
set -euo pipefail
cd "$(dirname "$0")/.."
[ ! -e /dev/vmclock0 ] || sudo chmod a+r /dev/vmclock0
sudo apt-get update -q >/dev/null
sudo apt-get install -yq autoconf automake libtool-bin make gcc xfsprogs xfslibs-dev uuid-dev \
	libattr1-dev libacl1-dev libaio-dev liburing-dev libcap-dev attr acl bc pkg-config time groff-base fio >/dev/null
for u in fsgqa fsgqa2 123456-fsgqa; do sudo useradd -m "$u" 2>/dev/null || true; done
export RS_POSIX_BASE=/tmp/posix RS_POSIX_SRC=/tmp/posix-src
exec scripts/posix.sh "$@"
