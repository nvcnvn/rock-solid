#!/bin/bash
# Builds Go commands into bin/, which git ignores, so no binary lands in a commit. Packages default to every command
# under cmd/ and tools/; the environment passes through (CGO_ENABLED=0 GOOS=linux for the release binary).
#   scripts/build.sh [package...]
set -euo pipefail
cd "$(dirname "$0")/.."
mkdir -p bin
[ $# -gt 0 ] || set -- ./cmd/... ./tools/...
go build -trimpath -o bin/ "$@"
