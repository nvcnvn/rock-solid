#!/bin/bash
# Writes the paths that start each path-triggered check: every directory its Go code compiles from
# (go list -deps, as built on the hosted runners' linux/amd64), go.mod, go.sum and the check's own files;
# for conform, what decides whether it runs (gate-changes.sh), each trace spec and the modules its model names (scripts/models.sh deps).
# Conform's go to scripts/conform-paths, which the gate and scripts/gate-branch.sh read; the posix,
# maelstrom and getting-started workflows' to every paths list of their triggers. --check, which lint
# runs, fails when a file differs from what it would write, so a new import cannot drop out of a check.
#   scripts/dep-paths.sh [--check]
set -euo pipefail
cd "$(dirname "$0")/.."
check=
case "${1:-}" in
"") ;;
--check) check=1 ;;
*) echo "usage: scripts/dep-paths.sh [--check]" >&2; exit 2 ;;
esac

# paths CHECK: CHECK's paths, one glob per line.
paths() {
	local pkgs own specs dirs
	case $1 in
	conform)
		pkgs=(-test ./internal/chunkstore ./internal/raftshard ./internal/lease ./internal/meta ./internal/fsclient ./tools/tracedata ./tools/votersdata ./tools/leasedata ./tools/recalldata ./tools/purgedata)
		specs=$(scripts/models.sh deps epoch/trace_epoch.cfg epoch/trace_lease.cfg voters/trace_voters.cfg recall/trace_recall.cfg purge/trace_purge.cfg keepbuf/trace_keepbuf.cfg) || exit 1
		own=($(grep -v '\.cfg$' <<<"$specs" | LC_ALL=C sort -u) 'models/epoch/trace_epoch.*' 'models/epoch/trace_lease.*' 'models/voters/trace_voters.*' 'models/recall/trace_recall.*' 'models/purge/trace_purge.*' 'models/keepbuf/trace_keepbuf.*'
			scripts/conform.sh scripts/models-fetch.sh scripts/conform-part.sh scripts/gate-changes.sh scripts/gate-keep.sh scripts/gate-plan.sh .github/workflows/conform.yml .github/workflows/gate.yml) ;;
	maelstrom) pkgs=(./tools/maelstrom) own=(scripts/maelstrom.sh .github/workflows/maelstrom.yml) ;;
	posix) pkgs=(-test ./cmd/rock-solid ./internal/frontend/fuse) own=(scripts/fuse-review.sh 'scripts/posix*' .github/workflows/posix.yml) ;;
	getting-started) pkgs=(./cmd/rock-solid) own=(docs/operator/getting-started.md scripts/getting-started.sh .github/workflows/getting-started.yml) ;;
	esac
	dirs=$(GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go list -deps -f '{{if not .Standard}}{{.Dir}}{{end}}' "${pkgs[@]}") || exit 1
	sed -n "s#^$PWD/##p" <<<"$dirs" | LC_ALL=C sort -u |
		awk '{ for (k in kept) if (index($0, k "/") == 1) next; kept[$0]; print $0 "/**" }'
	printf '%s\n' go.mod go.sum "${own[@]}"
}

# render CHECK: CHECK's file as this script writes it.
render() {
	if [ "$1" = conform ]; then
		paths conform
		return
	fi
	local list
	list=$(paths "$1") || exit 1
	LIST=$list awk -v wf="$1" '
		/^jobs:/ { jobs = 1 }
		items && /^ *- / { next }
		items && /^ *#/ { print wf ".yml: a comment inside a paths list, which dep-paths.sh would not rewrite" >"/dev/stderr"; exit 1 }
		{ items = 0 }
		!jobs && match($0, /^ +paths:/) {
			indent = substr($0, 1, RLENGTH - 6)
			print indent "paths:"
			n = split(ENVIRON["LIST"], p, "\n")
			for (i = 1; i <= n; i++) print indent "  - " p[i]
			items = 1
			next
		}
		{ print }' ".github/workflows/$1.yml"
}

stale=
for c in conform maelstrom posix getting-started; do
	f=.github/workflows/$c.yml
	[ "$c" != conform ] || f=scripts/conform-paths
	new=$(render "$c") || exit 1
	if [ -n "$check" ]; then
		diff -u "$f" <(echo "$new") >&2 || stale=1
	else
		echo "$new" >"$f"
	fi
done
[ -z "$stale" ] || { echo "dep-paths.sh: a check's paths are not what it compiles; run scripts/dep-paths.sh" >&2; exit 1; }
