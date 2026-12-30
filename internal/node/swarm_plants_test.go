package node

import (
	"flag"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

var swarmPlantName = flag.String("swarm.plant", "", "the swarmPlants bug to plant in TestTheSwarmRunKeepsItsInvariants")

// swarmPlants are bugs of one layer that a swarm run finds, each set before every
// step and as a mount starts. The rate of each scan was measured over its seeds; one that catches at 0 is for -swarm.plant alone: about 1 run in 25
// forgets a lock another process misses, which fsclient's TestASuccessorKeepsItsPredecessorsLocks and TestPlantedLockBugsFailTheLockRun show each time.
var swarmPlants = []struct {
	name    string
	set     func(w *swarmRun)
	seed    uint64
	catches int
	of      int
	inv     string
}{
	{"frees-first", eachMount((*fsclient.Mount).PlantFreesFirst), 2, 10, 25, invSwarmCalls},
	{"carries-once", eachMount((*fsclient.Mount).PlantCarriesOnce), 0, 5, 25, invSwarmCalls},
	{"cuts-nothing", eachMount((*fsclient.Mount).PlantNoCut), 0, 5, 25, invSwarmCalls},
	{"extends-over-purge", eachMount((*fsclient.Mount).PlantExtendOverPurge), 0, 5, 25, invSwarmCalls},
	{"lock-keeps-size", eachMount((*fsclient.Mount).PlantLockKeepsSize), 0, 5, 25, invSwarmCalls},
	{"own-end-as-size", eachMount((*fsclient.Mount).PlantSizeOwn), 0, 5, 25, invSwarmCalls},
	{"commits-on-own-log", eachReplica((*chunkstore.Replica).PlantCommitOnOwnLog), 4, 5, 25, invSwarmCalls},
	{"recovers-nothing", eachReplica((*chunkstore.Replica).PlantNoRecovery), 4, 5, 25, invSwarmCalls},
	{"activates-early", eachReplica((*chunkstore.Replica).PlantActivateEarly), 0, 24, 25, invSwarmDecided},
	{"reads-stop-short", stopReadsShort, 0, 20, 25, invSwarmCalls},
	{"forgets-locks", eachMount((*fsclient.Mount).PlantLocksDropped), 103, 0, 25, invSwarmCalls},
	{"keeps-left-locks", eachMount((*fsclient.Mount).PlantLeftLocksKept), 10, 4, 45, invSwarmCalls},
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

// stopReadsShort fails, while the jobs run, one in 20 of the READs of files that lost nothing whose read has bytes already, which no
// process sees as an error.
func stopReadsShort(w *swarmRun) {
	for _, m := range w.mounts {
		if n := 0; m.asked == nil {
			m.failLaterReads(func() bool { n++; return w.started && !w.draining && n%20 == 0 })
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

// Each planted bug that a few seeds find fails the swarm run by its invariant.
func TestTheSwarmRunFindsEveryPlant(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	for _, p := range swarmPlants {
		if p.catches == 0 {
			continue
		}
		if !seeds.Catch(t, &budget, p.seed, seeds.For(p.catches, p.of), func(seed uint64) (bool, error) {
			return breaks(newSwarmRun(t, seed, drawSwarm(seed), p.set).run(), p.inv)
		}) {
			t.Errorf("no seed found %s", p.name)
		}
	}
}
