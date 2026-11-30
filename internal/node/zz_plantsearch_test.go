package node

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

func TestZZPlantSearch(t *testing.T) {
	for _, p := range auditPlants {
		if p.check == "NoFenceWhileLeased" {
			continue
		}
		t.Run(p.check, func(t *testing.T) {
			tried, fired := 0, 0
			var errs []uint64
			seeds.Run(t, 0, 500, func(seed uint64) {
				r, a := newAuditRun(t, seed, loopPlants{})
				p.set(r)
				err := r.run()
				tried++
				fired += a.fired
				if err != nil {
					errs = append(errs, seed)
				}
				if slices.Contains(a.confirmed, p.check) {
					t.Errorf("FOUND %s seed %d: confirmed %v; run err %v", p.check, seed, a.confirmed, err)
				}
			})
			if !t.Failed() {
				t.Errorf("NONE %s: %d seeds, %d fired unconfirmed, run errors at %v", p.check, tried, fired, errs)
			}
		})
	}
}
