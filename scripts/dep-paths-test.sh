#!/bin/bash
# Plants in a throwaway clone each change scripts/dep-paths.sh --check must refuse: imports that widen a
# check's paths, one only Linux builds, and one go list cannot resolve, plus a comment inside a paths list.
set -euo pipefail
repo=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
git -c advice.detachedHead=false clone -q --shared "$repo" "$tmp/r"
cp "$repo"/scripts/{dep-paths.sh,models.sh} "$tmp/r/scripts/"
cd "$tmp/r"
scripts/dep-paths.sh
git add -A
git -c user.name=test -c user.email=test@example.com commit -q --allow-empty -m "the check under test"
mod=$(go list -m)

# expect WANT NAME MESSAGE: --check exits WANT and its output holds MESSAGE; the clone goes back to HEAD.
expect() {
	local got=0 out
	out=$(scripts/dep-paths.sh --check 2>&1) || got=$?
	if [ "$got" != "$1" ] || ! grep -q -F -- "$3" <<<"$out"; then
		echo "dep-paths-test: $2: exit $got, want $1 and \"$3\": $out" >&2
		exit 1
	fi
	git reset -q --hard
	git clean -q -fd
}

expect 0 "the tree as written" ""
# posix runs the kernel tests of cmd/rock-solid and internal/frontend/fuse through scripts/fuse-review.sh.
for d in $(GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go list -deps -test -f '{{if not .Standard}}{{.Dir}}{{end}}' ./cmd/rock-solid ./internal/frontend/fuse | sed -n "s#^$PWD/##p" | sort -u); do
	covered=
	for g in $(sed -n 's#^      - \(.*\)/\*\*$#\1#p' .github/workflows/posix.yml); do
		case $d/ in "$g"/*) covered=1 ;; esac
	done
	[ -n "$covered" ] || { echo "dep-paths-test: posix's kernel tests compile $d, which is not in its paths" >&2; exit 1; }
done
grep -qx '      - scripts/fuse-review.sh' .github/workflows/posix.yml || { echo "dep-paths-test: posix runs scripts/fuse-review.sh, which is not in its paths" >&2; exit 1; }
printf 'package main\n\nimport _ "%s/internal/loop"\n' "$mod" >tools/maelstrom/plant.go
expect 1 "maelstrom imports loop" "+      - internal/loop/**"
printf '//go:build linux\n\npackage main\n\nimport _ "%s/internal/lsm"\n' "$mod" >tools/maelstrom/plant_linux.go
expect 1 "maelstrom imports lsm on Linux only" "+      - internal/lsm/**"
printf 'package chunkstore_test\n\nimport _ "%s/internal/csi"\n' "$mod" >internal/chunkstore/plant_test.go
expect 1 "a conformance test imports csi" "+internal/csi/**"
printf 'package main\n\nimport _ "%s/internal/nosuch"\n' "$mod" >tools/maelstrom/plant.go
expect 1 "an import go list cannot resolve" "internal/nosuch"
awk '/^      - go.sum$/ { print "      # planted" } { print }' .github/workflows/posix.yml >posix.yml
mv posix.yml .github/workflows/posix.yml
expect 1 "a comment inside a paths list" "posix.yml: a comment inside a paths list"

printf 'package main\n\nimport _ "%s/internal/nosuch"\n' "$mod" >tools/maelstrom/plant.go
if scripts/dep-paths.sh 2>/dev/null; then
	echo "dep-paths-test: a write with an import go list cannot resolve passed" >&2
	exit 1
fi
git diff --quiet -- .github scripts || { echo "dep-paths-test: a failed write changed $(git diff --name-only)" >&2; exit 1; }
