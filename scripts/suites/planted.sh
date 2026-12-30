#!/bin/bash
# The same suite on a build with a bug planted in it: a truncate to a shorter length answers success and
# changes nothing. The suite must fail, by its own word, or its green runs prove nothing.
#   scripts/suites/planted.sh pjdfstest|cthon|fsx|xfstests [arguments of that suite's file]
# Exits 0 when the suite caught the bug.
set -euo pipefail
cd "$(dirname "$0")/../.."
case ${1:-} in
pjdfstest) says='^Result: FAIL' ;;
cthon) says='tests failed$' ;;
fsx) says='^(READ BAD DATA|Size error|.*LOG DUMP)' ;;
xfstests) says='^Failures: ' ;;
*) echo "planted.sh: no suite ${1:-named}" >&2; exit 2 ;;
esac

planted=$(mktemp -d)
git archive HEAD | tar -x -C "$planted"
cd "$planted"
sed -i 's/^\tresize := /&s.Size > was \&\& /' internal/fsclient/ns.go
grep -q 'resize := s.Size > was && ' internal/fsclient/ns.go || { echo "planted.sh: the bug no longer fits the code" >&2; exit 1; }

if "scripts/suites/$1.sh" "${@:2}" 2>&1 | tee suite.out; then
	echo "planted.sh: $1 passed a build that does not shorten files" >&2
	exit 1
fi
grep -qE "$says" suite.out || { echo "planted.sh: $1 failed, but not by finding the bug" >&2; exit 1; }
echo "== $1 caught the planted bug"
