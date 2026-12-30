package node

import (
	"flag"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

var swarmPlantName = flag.String("swarm.plant", "", "the swarmPlants bug to plant in TestTheSwarmRunKeepsItsInvariants")

// swarmPlants are bugs of one layer that a swarm run finds, each set before every
// step and as a mount starts. The rate of each scan was measured over its seeds; one that catches at 0 is for -swarm.plant alone, from the seed given, as too few
// seeds find it: fsclient's TestASuccessorKeepsItsPredecessorsLocks and TestPlantedLockBugsFailTheLockRun show a forgotten lock each time, the nodes run's
// audit (TestAuditorCatchesPlants) the two of the leader's and the primary's leases.
var swarmPlants = []struct {
	name    string
	set     func(w *swarmRun)
	seed    uint64
	catches int
	of      int
	inv     string
}{
	{"frees-first", eachMount((*fsclient.Mount).PlantFreesFirst), 3, 27, 38, invSwarmCalls},
	{"extends-over-purge", eachMount((*fsclient.Mount).PlantExtendOverPurge), 1, 20, 39, invSwarmCalls},
	{"own-end-as-size", eachMount((*fsclient.Mount).PlantSizeOwn), 0, 29, 40, invSwarmCalls},
	{"commits-on-own-log", eachReplica((*chunkstore.Replica).PlantCommitOnOwnLog), 6, 8, 34, invSwarmCalls},
	{"recovers-nothing", eachReplica((*chunkstore.Replica).PlantNoRecovery), 1, 15, 39, invSwarmCalls},
	{"activates-early", eachReplica((*chunkstore.Replica).PlantActivateEarly), 0, 16, 40, invSwarmDecided},
	{"reads-stop-short", stopReadsShort, 0, 37, 40, invSwarmCalls},
	{"forgets-locks", eachMount((*fsclient.Mount).PlantLocksDropped), 103, 0, 25, invSwarmCalls},
	{"acks-reachable", eachControl((*meta.Control).PlantAckReachableOnly), 30, 0, 71, invSwarmNames},
	{"fresh-grant", eachReplica((*chunkstore.Replica).PlantFreshGrantNoCheck), 19, 0, 21, invSwarmCalls},
	{"keeps-left-locks", eachMount((*fsclient.Mount).PlantLeftLocksKept), 10, 4, 30, invSwarmCalls},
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

func eachControl(plant func(*meta.Control)) func(*swarmRun) {
	return func(w *swarmRun) {
		for _, v := range w.vs {
			if v.h != nil && v.h.Control() != nil {
				plant(v.h.Control())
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
