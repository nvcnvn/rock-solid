#!/bin/bash
# posix-kills-selftest.sh [fsstress-kills] [pgbench-kills]: each suite of scripts/posix-kills.sh (both when none is
# named) must fail, by every case that is there for it, on a build whose restart has a bug planted. Needs what those
# suites need; about 7 minutes for fsstress-kills and up to 25 for pgbench-kills, whose server often cannot recover.
# What a plant that was not caught left is kept in $RS_POSIX_BASE (default $HOME/posix), as posix.sh keeps a failed run's.
set -euo pipefail
cd "$(dirname "$0")/.."
kept=${RS_POSIX_BASE:-$HOME/posix}
t=$(mktemp -d)
run= failed=0
# posix.sh ends its cluster and unmounts before the directory goes.
cleanup() {
	trap '' INT TERM
	[ -z "$run" ] || { kill -TERM "$run" 2>/dev/null || true; wait "$run" || true; }
	sudo rm -rf "$t"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

# planted <suite> <rounds> <what> <file> <sed expression> <case>...: every case, an extended regexp, fails with the plant.
planted() {
	local suite=$1 rounds=$2 what=$3 file=$4 plant=$5 case missed=
	shift 5
	echo "== posix-kills-selftest: $suite on a build with $what"
	sudo rm -rf "$t/repo" "$t/base" && mkdir "$t/repo" && git archive HEAD | tar -x -C "$t/repo"
	sed -i "$plant" "$t/repo/$file"
	! cmp -s "$file" "$t/repo/$file" || { echo "posix-kills-selftest FAIL: $file no longer takes the plant: $what" >&2; failed=1; return; }
	(cd "$t/repo" && RS_POSIX_BASE=$t/base KILLS_ROUNDS=$rounds exec scripts/posix.sh "$suite") >"$t/out" 2>&1 &
	run=$!
	wait "$run" || true
	run=
	grep -E '^(==|FAILED|posix.sh:|   [a-z])' "$t/out" || true
	for case; do grep -qE "^FAILED: $suite:$case( |\$)" "$t/out" || missed+=" $suite:$case"; done
	[ -n "$missed" ] || return 0
	tail -30 "$t/out"
	mkdir -p "$kept" && mv "$t"/base/kept.* "$kept/" 2>/dev/null || true
	echo "posix-kills-selftest FAIL: not caught by$missed: $what" >&2
	failed=1
}

for s in ${*:-fsstress-kills pgbench-kills}; do
	case $s in
	fsstress-kills)
		planted $s 1 "a call resent to the successor taken for a new one, so done twice" \
			internal/fsclient/firstsent.go '/^func (m \*Machine) mutating/,/^}/s/ &^ fuseproto.UniqueResend//' late-twice '(short|lapse):calls'
		planted $s 0 "a truncate resent to the successor answered and not done" \
			internal/fsclient/ns.go 's/^\tresize := /&o.req.Unique\&fuseproto.UniqueResend == 0 \&\& /' late-truncate
		planted $s 0 "a rename resent to the successor answered and not done" \
			internal/fsclient/fsclient.go 's/^\t\tm\.rename(o, out)$/\t\tif o.req.Unique\&fuseproto.UniqueResend != 0 { m.empty(o, out) } else { m.rename(o, out) }/' late-rename
		;;
	pgbench-kills)
		planted $s 1 "an fsync answered before the file's writes are out" \
			internal/fsclient/io.go 's/(!n.wrote || m.plant.syncsNothing/(!n.wrote || o.req.Opcode == fuseproto.OpFsync || m.plant.syncsNothing/' \
			late-synced '(daemon-[a-z]+|lapse|both):(commits|recovery|amcheck)'
		;;
	*) echo "posix-kills-selftest.sh: no plant for $s" >&2 && exit 2 ;;
	esac
done
[ "$failed" = 0 ] && echo "posix-kills-selftest: every plant was caught"
exit "$failed"
