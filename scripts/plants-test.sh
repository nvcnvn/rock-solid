#!/bin/bash
# Plants files in a throwaway clone that set plants every way Go can, beside reads, strings, comments and a test that
# sets one, and checks the sans-IO analyzer reports exactly the lines marked "// set", since a check that cannot fail passes too.
set -euo pipefail
repo=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
git -c advice.detachedHead=false clone -q --shared "$repo" "$tmp/r"
cp "$repo"/tools/sansio/*.go "$tmp/r/tools/sansio/"
cd "$tmp/r"
GOTOOLCHAIN=$(sed -n 's/^toolchain //p' go.mod)
export GOTOOLCHAIN
mkdir -p internal/zzplant cmd/zzplant
cat >internal/zzplant/plant.go <<'EOF'
package zzplant

import "github.com/nvcnvn/rock-solid/internal/meta"

type config struct{ PlantBlock, Other bool }

type machine struct{ cfg config }

func (m *machine) PlantSkip() {}

func plants(c *meta.Control, m *machine) bool {
	c.PlantEvictAtOnce() // set
	m.cfg.PlantBlock = true // set
	other := false
	other, m.cfg.PlantBlock = true, false // set
	(m.cfg.PlantBlock) = true // set
	f := m.PlantSkip // set
	f()
	m.cfg.
		PlantBlock = true // set
	_ = config{PlantBlock: true} // set
	p := &m.cfg.PlantBlock // set
	*p = true
	return other
}

// clean only reads plants and names them in strings and comments: m.cfg.PlantBlock = true, c.PlantEvictAtOnce().
func clean(m *machine) bool {
	s := "m.cfg.PlantBlock = true; c.PlantEvictAtOnce(); config{PlantBlock: true}"
	Planted, PlantedOther := len(s), m.cfg.Other // PlantBlock = true
	_, _ = Planted, PlantedOther
	if m.cfg.PlantBlock == true || m.cfg.PlantBlock != false {
		return m.cfg.PlantBlock
	}
	read := m.cfg.PlantBlock
	return read
}
EOF
cat >internal/zzplant/plant_test.go <<'EOF'
package zzplant

import "testing"

func TestPlant(t *testing.T) {
	m := &machine{cfg: config{PlantBlock: true}}
	m.cfg.PlantBlock = true
	m.PlantSkip()
	_ = plants
	_ = clean
}
EOF
cat >cmd/zzplant/main.go <<'EOF'
package main

import "github.com/nvcnvn/rock-solid/internal/meta"

func main() {
	var c *meta.Control
	c.PlantEvictAtOnce() // set
}
EOF
go build -o "$tmp/sansio" ./tools/sansio
if out=$(go vet -vettool="$tmp/sansio" ./internal/zzplant ./cmd/zzplant 2>&1); then
	echo "plants-test: the analyzer passed a plant set: $out" >&2
	exit 1
fi
want=$(grep -n '// set$' internal/zzplant/*.go cmd/zzplant/*.go | cut -d: -f1,2 | sort)
got=$(echo "$out" | grep -o '[[:alnum:]_./]*zzplant/[[:alnum:]_]*\.go:[0-9]*' | sed 's#^\./##' | sort -u)
if [ "$got" != "$want" ]; then
	echo "plants-test: reported lines differ from the lines marked // set" >&2
	diff <(echo "$want") <(echo "$got") >&2 || true
	echo "$out" >&2
	exit 1
fi
