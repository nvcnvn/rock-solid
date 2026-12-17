#!/bin/bash
# selftest.sh: the daily tools' own tests, every runner, VM and GitHub call stubbed and their state in a folder of its own; then
# each Python tool parses, and shellcheck, where installed, names nothing. lint runs it when one of them changes.
set -euo pipefail
cd "$(dirname "$0")"
t=$(mktemp -d)
trap 'rm -rf "$t"' EXIT
export RS_DEV_STATE=$t/state RS_DEV_HOSTS=$t/none
for f in *-selftest.sh; do
	bash "$f" >"$t/out" 2>&1 || { cat "$t/out" >&2; echo "selftest: $f failed" >&2; exit 1; }
done
python3 preempt.py --selftest >"$t/out"
for f in *.py; do python3 -c 'import sys; compile(open(sys.argv[1]).read(), sys.argv[1], "exec")' "$f"; done
sc=no
! command -v shellcheck >/dev/null || { shellcheck -S warning ./*.sh; sc=; }
echo "selftest: $(ls ./*-selftest.sh | wc -l | tr -d " ") shell tests, preempt.py, ${sc:+$sc }shellcheck: ok"
