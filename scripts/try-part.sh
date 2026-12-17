#!/bin/bash
# One job's part of a command a try run splits across its jobs (try.yml), run from the root of the tree to check:
#   SHARD=0 SHARDS=3 scripts/try-part.sh 'go test -count=1 ./internal/...'
# The command is one shell line, with or without variables before it. go and scripts/gate-test.sh take the packages given
# as ./paths in turn, scripts/seeds.sh its share of every test's seeds (it reads SHARD and SHARDS itself), and any other
# command runs in the first part alone. A go test with -run fails when a package has no test it names. RS_WRAP, if set,
# runs the command (an rs-ci runner books its cpu in the Mac's ledger with it). The output of scripts/models.sh is also
# kept in MODELS_LOG, if set, for
#   scripts/try-part.sh --passes LOG 'scripts/models.sh ci epoch'
# which prints passes=, the matrix of try.yml's passes job (scripts/gate-plan.sh --passes of the tree): nothing when LOG
# does not exist or the tree's gate-plan.sh predates it.
set -euo pipefail
if [ "${1:-}" = --passes ]; then
	log=${2:?usage: $0 --passes LOG COMMAND}
	[ -f "$log" ] && grep -q '^--passes)' scripts/gate-plan.sh || exit 0
	eval "set -- $3"
	passes=$(scripts/gate-plan.sh --passes "$log" "$@")
	echo "passes=$passes"
	exit 0
fi
command=${1:?usage: SHARD=i SHARDS=n $0 COMMAND}
export SHARD=${SHARD:-0} SHARDS=${SHARDS:-1}
eval "set -- $command"
i=1
while [[ ${!i:-} == env || ${!i:-} == *=* ]]; do i=$((i + 1)); done
case ${!i:-} in
scripts/seeds.sh) ;;
go | scripts/gate-test.sh)
	[ "$SHARDS" = 1 ] || {
	args=() pkgs=()
	for a in "$@"; do
		if [[ $a == ./third_party/raft ]]; then
			# A module of its own, which go list ./... does not name.
			[ "$SHARD" != 0 ] || args+=("$a")
		elif [[ $a == ./* ]]; then pkgs+=("$a"); else args+=("$a"); fi
	done
	mine=
	[ ${#pkgs[@]} -eq 0 ] || mine=$(go list "${pkgs[@]}" | awk -v i="$SHARD" -v n="$SHARDS" '(NR - 1) % n == i')
	[ -n "$mine" ] || [ "$SHARD" = 0 ] || { echo "no package in this part"; exit 0; }
	# shellcheck disable=SC2086
	set -- "${args[@]}" $mine
	}
	;;
*) [ "$SHARD" = 0 ] || { echo "only the first part runs $command"; exit 0; } ;;
esac
echo "part $SHARD of $SHARDS: $*"
case ${!i:-}" $* " in
scripts/models.sh*) ${RS_WRAP:-} env "$@" | tee "${MODELS_LOG:-/dev/null}" ;;
go\ *" -run"*)
	${RS_WRAP:-} env "$@" 2>&1 | awk '/no tests to run/ { n = 1 } { print; fflush() } END { if (n) print "a package has no test the -run filter names"; exit n }' ;;
*) ${RS_WRAP:-} env "$@" ;;
esac
