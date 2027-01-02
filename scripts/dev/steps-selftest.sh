#!/bin/bash
# steps-selftest.sh: steps.py over two made-up sessions: kinds, steps and files are counted, an old session is not, and nothing a session said is printed.
set -uo pipefail
here=$(cd "$(dirname "$0")" && pwd)
T=$(cd "$(mktemp -d)" && pwd -P)
trap 'rm -rf "$T"' EXIT
export HOME=$T/home
git init -q "$T/r"; mkdir -p "$T/r/scripts"; cp "$here/steps.py" "$T/r/scripts/"; (cd "$T/r" && git add -A)
p=$HOME/.claude/projects/$(tr /. -- <<<"$T/r")-w; mkdir -p "$p"
call() { printf '{"message":{"role":"assistant","id":"%s","content":[{"type":"tool_use","id":"%s","name":"Bash","input":{"command":"%s"}}]}}\n{"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"%s","content":"%s"}]}}\nnot json\n' "$1" "$1" "$2" "$1" "$3"; }
{ call a 'cd /x; sleep 30; tail x.log' SECRET; call b 'sed -n 1,9p a.go scripts/steps.py scripts/gone.py' 0123456789; } >"$p/1.jsonl"
call a 'python3 /tmp/SECRET/mut.py' x >"$p/2.jsonl"
call a 'res ls' x >"$p/3.jsonl"; touch -t 202001010000 "$p/3.jsonl"
out=$("$T/r/scripts/steps.py") fail=0
has() { grep -qE -- "$1" <<<"$out" || { echo "FAIL no /$1/ in:"; printf '%s\n' "$out"; fail=1; }; }
has '^2 sessions in 8 days, 3 calls'; has '^a wait loop \(until, sleep\) +1 +1 .* 100\.0 %$'; has '^sleeps, then looks +1 +1 '; has '^prints lines of a Go file by number +1 +1 +0 +10$'
has '^plants mutants by a script of its own +1 +1 '; has '^res ls +0 +0 '; has '^scripts/steps\.py +1 +1 '
! grep -qE 'SECRET|gone\.py' <<<"$out" || { echo "FAIL it prints what a session said"; fail=1; }
[ $fail = 0 ] && echo "steps-selftest: ok"
exit $fail
