package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// The old-table client runs that draw a held primary (failRng's first draw) still catch the
// below-floor plant: the hold starts only while no fault runs, so a cut across the fence runs as
// drawn.
func TestHeldPrimaryRunsStillCatchTheBelowFloorPlant(t *testing.T) {
	t.Parallel()
	for seed := range uint64(200) {
		if !core.NewRand(seed^0xfa11).Chance(1, 2) {
			continue
		}
		if ok, _ := breaks(runReadRun(t, seed, true, true, &readPlant{inv: invLockOrder, set: func(r *readRun) { r.oldTable, r.d.replicaPlants.belowFloor = true, true }}), invLockOrder); ok {
			return
		}
	}
	t.Fatalf("no held-primary seed of the first 200 of the old-table run broke %q with belowFloor planted", invLockOrder)
}
