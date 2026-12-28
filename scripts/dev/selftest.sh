#!/bin/bash
# selftest.sh: the daily tools' own tests, every runner, VM and GitHub call stubbed and their state in a folder of its own; then
# each Python tool parses, and shellcheck, where installed, names nothing. lint runs it when one of them changes.
set -euo pipefail
cd "$(dirname "$0")"
t=$(mktemp -d)
trap 'rm -rf "$t"' EXIT
# The tests are of the Mac's tools on any machine; cloud-selftest.sh turns them into a cloud session's for itself.
export RS_DEV_HOSTS=$t/none RS_DEV_CLOUD=
# git's cleanup in the background packs a scratch repository's objects away beneath a clone of it, which then fails.
export GIT_CONFIG_COUNT=2 GIT_CONFIG_KEY_0=maintenance.auto GIT_CONFIG_VALUE_0=false GIT_CONFIG_KEY_1=gc.auto GIT_CONFIG_VALUE_1=0
# Two at a time, the longest (lane's) first, beside the rest in turn: more would race the tests that time
# background processes with sleeps.
# lane.py batch needs git 2.45, which cloud machines and the laptop lack, and only the Mac runs it. The gate's machine has it, and must run the test.
skip=
[ -n "${GITHUB_ACTIONS:-}" ] || [[ $(git cherry-pick -h 2>&1) == *--empty* ]] || skip=batch-selftest.sh
{ echo lane-selftest.sh; ls ./*-selftest.sh | sed 's|^\./||' | grep -vx -e lane-selftest.sh -e "${skip:-none}"; } |
	xargs -P "${SELFTEST_JOBS:-2}" -I{} bash -c 'mkdir "$2/$1.d"; RS_DEV_STATE=$2/$1.d/state bash "$1" </dev/null >"$2/$1.out" 2>&1 || touch "$2/$1.failed"; echo "$SECONDS s $1"' _ {} "$t" | sort -rn | paste -s -d, -
failed=
for f in ./*-selftest.sh; do
	f=${f#./}
	[ ! -e "$t/$f.failed" ] || { cat "$t/$f.out" >&2; echo "selftest: $f failed" >&2; failed=1; }
done
[ -z "$failed" ]
python3 preempt.py --selftest >"$t/out"
python3 flow.py --selftest
for f in *.py; do python3 -c 'import sys; compile(open(sys.argv[1]).read(), sys.argv[1], "exec")' "$f"; done
sc=no
! command -v shellcheck >/dev/null || { shellcheck -S warning ./*.sh; sc=; }
[ -z "$skip" ] || echo "selftest: NOT RUN: $skip: $(git --version) has no cherry-pick --empty; the gate runs it"
echo "selftest: $(ls ./*-selftest.sh | wc -l | tr -d " ") shell tests, preempt.py, flow.py, ${sc:+$sc }shellcheck: ok"
