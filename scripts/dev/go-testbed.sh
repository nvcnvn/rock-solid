#!/bin/bash
# go-testbed.sh, sourced by the selftests of testsum.sh, after.sh, mutants.py and fn.sh: a throwaway Go module with a copy of these tools in dev/, the
# current folder; is and has judge $out, and ok ends the test.
set -uo pipefail
here=$(cd "$(dirname "$0")" && pwd)
T=$(cd "$(mktemp -d)" && pwd -P)
trap 'rm -rf "$T"' EXIT
out=
GOCACHE=$(go env GOCACHE) GOMODCACHE=$(go env GOMODCACHE)
export T GOCACHE GOMODCACHE GOFLAGS='' HOME=$T/home RS_DEV_STATE=$T/state RS_DEV_HOSTS=$T/none RS_DEV_MACHINES=$T/machines GITHUB_REPOSITORY=o/r PATH=$T/bin:$PATH MUTANTS_BOOKED=1 AFTER_LOOK=0.3
mkdir -p "$HOME" "$T/bin" "$T/state/runs" "$T/r/internal/a" "$T/r/spikes"; echo 'mac self 12 52 - -' >"$T/machines"
fail=0
bad() { echo "FAIL $1:"; printf '%s\n' "$out" | sed 's/^/     /'; fail=1; }
is() { [ "$out" = "$2" ] || { bad "$1, want"; printf '%s\n' "$2" | sed 's/^/     /'; }; }
ok() { [ $fail = 0 ] && echo "$(basename "$0" .sh): ok"; exit $fail; }
has() { grep -qE -- "$2" <<<"$out" || bad "$1: no /$2/ in"; }
git init -q "$T/r"; cp -R "$here" "$T/r/dev"; cd "$T/r" || exit
printf 'module github.com/o/r\n\ngo 1.24\n' >go.mod
cat >internal/a/a.go <<'G'
package a

// Sum adds,
// twice.
func Sum(a, b int) int {
	const text = `
}
`
	return a + b
}

type (
	// Box holds one.
	Box struct {
		n int
	}
	other int
)

func (b *Box) Sum() int { return Sum(b.n, 0) }

func far(n int) int {
	if n > 100 {
		return 1
	}
	return Sum(n, n)
}
G
cat >internal/a/a_test.go <<'G'
package a

import "testing"

func TestSum(t *testing.T) {
	for range 3 {
		t.Log("a step")
	}
	if got := Sum(1, 2); got != 3 {
		t.Fatalf("got %d\nreplay: go test ./internal/a -run '^TestSum$' -seed 7", got)
	}
}

func TestBox(t *testing.T) {
	t.Run("zero", func(t *testing.T) {
		if (&Box{}).Sum() != 0 {
			t.Fatal("not zero")
		}
	})
	_ = far(1)
}
G
