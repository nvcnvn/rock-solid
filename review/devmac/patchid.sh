#!/bin/bash
# A second fetch drops a new cloud commit whose patch id is empty or equals one the lane has.
. "$(dirname "$0")/bed.sh"
# try NAME: compares the tree of the lane with the cloud's after the second fetch.
try() {
	lane fetch "cloud/$1" || { echo "$1: fetch stopped"; say; return; }
	if [ "$(r rev-parse "$1^{tree}")" = "$(c rev-parse "HEAD^{tree}")" ]; then echo "$1: ok"; else echo "$1: LOST: cloud $(c log --format=%s origin/main..HEAD | wc -l) commits, lane $(r rev-list --count main.."$1"):"; r diff --summary --stat "$1" "origin/cloud/$1" | sed 's/^/    /'; say; fi
}
b() { c add -A; c commit -qm "$1"; c push -q origin HEAD; }
session chmod origin/main; wrote s.sh one; lane fetch cloud/chmod; chmod +x "$T/cloud/s.sh"; b "make s.sh a program"; try chmod
session rename origin/main; wrote a.go one; lane fetch cloud/rename; c mv a.go b.go; b "rename a.go"; try rename
session empty origin/main; wrote a.go one; lane fetch cloud/empty; : >"$T/cloud/__init__.py"; b "an empty file"; try empty
session binary origin/main; head -c 200 /dev/urandom >"$T/cloud/x.bin"; b "x.bin"; head -c 200 /dev/urandom >"$T/cloud/x.bin"; b "x.bin again"; lane fetch cloud/binary; head -c 200 /dev/urandom >"$T/cloud/x.bin"; b "x.bin a third time"; try binary
session again origin/main; wrote f.go one; c revert --no-edit HEAD >/dev/null; c push -q origin HEAD; lane fetch cloud/again; c revert --no-edit HEAD >/dev/null; c push -q origin HEAD; try again
session space origin/main; wrote f.go "a b"; lane fetch cloud/space; printf 'x\n' >"$T/cloud/g.go"; b g; lane fetch cloud/space; printf 'ab\n' >"$T/cloud/f.go"; b "f.go: 1"; printf 'a b\n' >"$T/cloud/f.go"; b "f.go: 2"; try space
session indent origin/main; printf 'if x {\nfoo()\n}\n' >"$T/cloud/f.go"; b "f.go"; printf 'if x {\n\tfoo()\n}\n' >"$T/cloud/f.go"; b "indent"; lane fetch cloud/indent; printf 'if x {\nfoo()\n}\n' >"$T/cloud/f.go"; b "indent taken back"; try indent
