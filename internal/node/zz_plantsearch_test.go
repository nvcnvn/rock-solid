package node

import (
	"os"
	"strconv"
	"testing"
)

func TestZZPlantSearch(t *testing.T) {
	from, _ := strconv.Atoi(os.Getenv("FROM"))
	n, _ := strconv.Atoi(os.Getenv("N"))
	for _, p := range auditPlants {
		if p.check != os.Getenv("CHECK") {
			continue
		}
		for seed := uint64(from); seed < uint64(from+n); seed++ {
			r, a := newAuditRun(t, seed, loopPlants{})
			p.set(r)
			err := r.run()
			t.Logf("RESULT %s seed %d: confirmed %v; run err %v", p.check, seed, a.confirmed, err)
		}
	}
}
