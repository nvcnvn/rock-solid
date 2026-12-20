#!/bin/bash
# selftest.sh: the daily tools' own tests, every runner, VM and GitHub call stubbed and their state in a folder of its own; then
# each Python tool parses, and shellcheck, where installed, names nothing. lint runs it when one of them changes.
set -euo pipefail
cd "$(dirname "$0")"
t=$(mktemp -d)
trap 'rm -rf "$t"' EXIT
export RS_DEV_HOSTS=$t/none
# Two at a time, the longest (lane's, over half the time) beside the rest in turn: more would race the tests that time
# background processes with sleeps.
{ echo lane-selftest.sh; ls ./*-selftest.sh | sed 's|^\./||' | grep -vx lane-selftest.sh; } |
	xargs -P 2 -I{} bash -c 'mkdir "$2/$1.d"; RS_DEV_STATE=$2/$1.d/state bash "$1" </dev/null >"$2/$1.out" 2>&1 || touch "$2/$1.failed"' _ {} "$t"
failed=
for f in ./*-selftest.sh; do
	f=${f#./}
	[ ! -e "$t/$f.failed" ] || { cat "$t/$f.out" >&2; echo "selftest: $f failed" >&2; failed=1; }
done
[ -z "$failed" ]
python3 preempt.py --selftest >"$t/out"
for f in *.py; do python3 -c 'import sys; compile(open(sys.argv[1]).read(), sys.argv[1], "exec")' "$f"; done
sc=no
! command -v shellcheck >/dev/null || { shellcheck -S warning ./*.sh; sc=; }
echo "selftest: $(ls ./*-selftest.sh | wc -l | tr -d " ") shell tests, preempt.py, ${sc:+$sc }shellcheck: ok"
