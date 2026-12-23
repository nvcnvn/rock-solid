#!/bin/bash
# kills-try.sh <posix.sh args>: temporary, a hosted run with its tools and what it kept shown.
sudo apt-get update -q >/dev/null; sudo apt-get install -yq autoconf automake libtool-bin make gcc xfsprogs xfslibs-dev uuid-dev libattr1-dev libacl1-dev libaio-dev liburing-dev libcap-dev attr acl bc rsync strace postgresql >/dev/null
uname -r
export RS_POSIX_BASE=$HOME/pk
sed -i '/^expected+=("[a-z]*-kills:/d' scripts/posix.sh
[ "$1" != selftest ] || { git checkout -q scripts/posix.sh; exec scripts/posix-kills-selftest.sh "$2"; }
if [ "$1" = soak ]; then
	FSX_OPS=200 scripts/posix.sh fsx && RS_SOAK_MINUTES=30 RS_SOAK_FAULTS=kill-client RS_SOAK_BASE=$HOME/pk scripts/soak.sh
	exit
fi
scripts/posix.sh "$@"; rc=$?
for k in "$RS_POSIX_BASE"/kept.*; do [ -d "$k" ] && [[ $k != */kept.pg-* ]] || continue
	for f in "$k"/node-1*.log; do echo "#### $f"; grep '^20[0-9][0-9]/' "$f" | cut -c1-250 | head -60; done
	for f in "$k"/pg.log "$k"/pgbench.log; do [ -e "$f" ] && echo "#### $f" && grep -v 'aborted in command\|terminating connection\|exited current' "$f" | tail -60 | cut -c1-250; done
	echo "#### PANICs"; grep -h "PANIC: " "$k/pg.log" | cut -c1-250 | head -40
done
exit $rc
