#!/bin/bash
# mutants-selftest.sh: mutants.py: each verdict, and the worktree as it was.
set -uo pipefail
. "$(dirname "$0")/go-testbed.sh"
cat >"$T/m" <<'M'
[("minus", "internal/a/a.go", "return a + b", "return a - b"),
 ("far", "internal/a/a.go", "n > 100", "n > 101"),
 ("crash", "internal/a/a.go", "	if n > 100 {", """	if n > 0 {
		panic("gone")
	}
	if n > 100 {"""),
 ("two", "internal/a/a.go", "return a + b", "return a + b + 1", "internal/a/a.go", "n > 100", "n > 102"),
 ("none", "internal/a/a.go", "return a + b", "return a + c")]
M
out=$(dev/mutants.py -j 3 "$T/m" -- go test ./internal/a 2>&1); rc=$?
[ $rc = 2 ] || bad "mutants: exit $rc with one that does not build"
has "minus" '^minus +KILLED +[0-9]+ s  TestSum$'; has "far" '^far +SURVIVED '; has "crash" '^crash +KILLED .*TestBox$'
has "two" '^two +KILLED .*TestSum, TestBox/zero$'; has "none" '^none +NOT BUILT +[0-9]+ s  internal/a/a\.go:[0-9:]+ undefined: c'; has "the sum" '^mutants: 5: '
[ -z "$(git -C "$T/r" status --short internal | grep -v '^??')" ] && grep -q 'return a + b$' internal/a/a.go || bad "a mutant stayed in the worktree"
dev/mutants.py "$T/m" minus -- go test ./internal/a >/dev/null 2>&1 || bad "mutants: a killed mutant's exit is not 0"
dev/mutants.py "$T/m" far -- go test ./internal/a >/dev/null 2>&1; [ $? = 1 ] || bad "mutants: a survivor's exit is not 1"
out=$(dev/mutants.py "$T/m" minus -- go test -run TestNone ./internal/a 2>&1); has "no test" 'the command runs no test'
out=$(dev/mutants.py "$T/m" minus -- false 2>&1); has "red from the start" 'the unchanged code fails the command'
printf '[("x", "internal/a/a.go", "int", "uint"), ("y", "internal/a/b.go", "a", "b")]' >"$T/m2"
out=$(dev/mutants.py "$T/m2" -- touch "$T/ran" 2>&1); has "old text twice" 'x: the old text occurs [0-9]+ times'; has "no file" 'y: internal/a/b.go is no Go file'
[ ! -e "$T/ran" ] || bad "mutants ran with a mutant it cannot make"
# --box sends FILE inside the command.
printf '#!/bin/bash\necho "$BOXRUN_CPU $BOXRUN_MEM"; "$T/r/dev/${1##*/}" "${@:2}"\n' >dev/boxrun.sh
out=$(dev/mutants.py --box "$T/m" minus -- go test ./internal/a 2>&1); has "booked" '^4 6$'; has "in the box" '^minus +KILLED'
ok
