#!/bin/bash
# posix-kills-selftest.sh [fsstress-kills] [pgbench-kills]: each suite of scripts/posix-kills.sh (both when none is
# named) must fail, by the case that is there for it, on a build whose restart has a bug planted. Needs what those
# suites need; about 5 minutes each.
set -euo pipefail
cd "$(dirname "$0")/.."
t=$(mktemp -d)
trap 'sudo rm -rf "$t"' EXIT
failed=0

# planted <suite> <a regexp the failed run prints> <what> <file> <sed expression>. A failure accepted until its issue is
# fixed is no excuse here.
planted() {
	echo "== posix-kills-selftest: $1 on a build with $3"
	rm -rf "$t/repo" && mkdir "$t/repo" && git archive HEAD | tar -x -C "$t/repo"
	sed -i "$5" "$t/repo/$4"
	sed -i '/^expected+=("[a-z]*-kills:/d' "$t/repo/scripts/posix.sh"
	! cmp -s "$4" "$t/repo/$4" || { echo "posix-kills-selftest FAIL: $4 no longer takes the plant: $3" >&2; failed=1; return; }
	(cd "$t/repo" && RS_POSIX_BASE=$t/base KILLS_ROUNDS=${KILLS_ROUNDS:-1} scripts/posix.sh "$1") >"$t/out" 2>&1 || true
	grep -E '^(==|FAILED|posix.sh:|   [a-z])' "$t/out" || true
	grep -q "^FAILED: $1:" "$t/out" && grep -qE "$2" "$t/out" || { tail -30 "$t/out"; echo "posix-kills-selftest FAIL: $1 passed, or failed elsewhere, with $3" >&2; failed=1; }
}

for s in ${*:-fsstress-kills pgbench-kills}; do
	case $s in
	fsstress-kills)
		planted $s '^FAILED: fsstress-kills:[a-z]*:calls' "a call resent to the successor taken for a new one, so done twice" \
			internal/fsclient/firstsent.go '/^func (m \*Machine) mutating/,/^}/s/ &^ fuseproto.UniqueResend//'
		;;
	pgbench-kills)
		planted $s ' [1-9][0-9]* lost,' "an fsync answered before the file's writes are out" \
			internal/fsclient/io.go 's/(!n.wrote || m.plant.syncsNothing/(!n.wrote || o.req.Opcode == fuseproto.OpFsync || m.plant.syncsNothing/'
		;;
	*) echo "posix-kills-selftest.sh: no plant for $s" >&2 && exit 2 ;;
	esac
done
[ "$failed" = 0 ] && echo "posix-kills-selftest: every plant was caught"
exit "$failed"
