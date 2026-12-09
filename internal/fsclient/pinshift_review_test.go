package fsclient

import (
	"errors"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// Review (testpin): the three fsclient pins 3df341971 moved (staleKept 27 -> 126, readPastWrite
// 49 -> 246, the dump run 235 -> 698) are the shifts seeds.Catch is meant to follow. Scanned from
// their pins before that shift, over plantSeeds, each must still find its plant.
func TestPlantScansFollowTheLastShiftFromTheirOldPins(t *testing.T) {
	for _, c := range []struct {
		name string
		old  uint64
		run  func(seed uint64) bool
	}{
		{"staleKept", 27, func(seed uint64) bool {
			r := newFSRun(t, seed, plants{staleKept: true})
			r.inv.Only(invCloseToOpen)
			return broke(r.run(), invCloseToOpen)
		}},
		{"readPastWrite", 49, func(seed uint64) bool {
			r := newFSRun(t, seed, plants{readPastWrite: true})
			r.inv.Only(invOwnWrites)
			return broke(r.run(), invOwnWrites)
		}},
		{"failedOpenKept, adopting", 235, func(seed uint64) bool {
			r := newFSRun(t, seed, plants{failedOpenKept: true})
			r.adopting, r.writeBack = true, true
			r.inv.Only(invAdopted)
			var v *sim.Violation
			return errors.As(r.run(), &v)
		}},
	} {
		if !seeds.Catch(t, c.old, plantSeeds, c.run) {
			t.Errorf("%s: no seed of %d from its old pin %d caught it", c.name, plantSeeds, c.old)
		}
	}
}
