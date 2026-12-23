package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// The truncate run whose processes close half their files with no FLUSH keeps its invariants: what a
// last RELEASE commits claims no byte another node's truncate cut, and is all there.
func TestTheTruncateRunKeepsItsInvariantsClosingSilently(t *testing.T) {
	seeds.Run(t, 1, 10, func(seed uint64) {
		r := newTruncRun(t, seed, plants{})
		r.silent, r.writeBack = true, seed%2 == 1
		if err := r.run(); err != nil {
			t.Errorf("seed %d: %v", seed, err)
		}
	})
}

// The adoption run whose processes close half their files with no FLUSH keeps its invariants.
func TestTheMountsAdoptionRunKeepsItsInvariantsClosingSilently(t *testing.T) {
	seeds.Run(t, 1, 10, func(seed uint64) {
		r := newFSRun(t, seed, plants{})
		r.silent, r.adopting, r.writeBack = true, true, seed%2 == 0
		if err := r.run(); err != nil {
			t.Errorf("seed %d: %v", seed, err)
		}
	})
}
