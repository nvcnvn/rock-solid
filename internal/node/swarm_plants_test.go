package node

import (
	"flag"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

var swarmPlantName = flag.String("swarm.plant", "", "the swarmPlants bug to plant in TestTheSwarmRunKeepsItsInvariants")

// swarmPlants are bugs of one layer that a swarm run finds by its processes' calls, each set before every
// step. The rate of each scan was measured over its seeds.
var swarmPlants = []struct {
	name    string
	set     func(w *swarmRun)
	seed    uint64
	catches int
	of      int
}{
	{"frees-first", eachMount((*fsclient.Mount).PlantFreesFirst), 2, 10, 25},
	{"commits-on-own-log", eachReplica((*chunkstore.Replica).PlantCommitOnOwnLog), 4, 5, 25},
	{"recovers-nothing", eachReplica((*chunkstore.Replica).PlantNoRecovery), 4, 5, 25},
}

func eachMount(plant func(*fsclient.Mount)) func(*swarmRun) {
	return func(w *swarmRun) {
		for _, m := range w.mounts {
			if m.g != nil {
				plant(m.g)
			}
		}
	}
}

func eachReplica(plant func(*chunkstore.Replica)) func(*swarmRun) {
	return func(w *swarmRun) {
		w.stores(func(d *Device) { plant(d.Replica()) })
	}
}

func flaggedPlant(t testing.TB) func(*swarmRun) {
	for _, p := range swarmPlants {
		if p.name == *swarmPlantName {
			return p.set
		}
	}
	if *swarmPlantName != "" {
		t.Fatalf("no swarm plant %q", *swarmPlantName)
	}
	return nil
}

// Each planted bug that a few seeds find fails the swarm run, by what its processes see alone.
func TestTheSwarmRunFindsEveryPlant(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	for _, p := range swarmPlants {
		if p.catches == 0 {
			continue
		}
		if !seeds.Catch(t, &budget, p.seed, seeds.For(p.catches, p.of), func(seed uint64) (bool, error) {
			return breaks(newSwarmRun(t, seed, drawSwarm(seed), p.set).run(), invSwarmCalls)
		}) {
			t.Errorf("no seed found %s", p.name)
		}
	}
}
