package node

import (
	"flag"
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

var reviewReadBack = flag.Bool("review.readback", true, "read the commit job's files back once the run ended")

// readSynced reads every commit file whole through each mount once the run settled, and checks it holds what an
// fsync answered.
func (w *swarmRun) readSynced() (int, error) {
	n := 0
	for _, m := range w.mounts {
		p := m.procs[0]
		for i := 0; i < len(w.syncs); i += 2 {
			f := &w.syncs[i]
			name := fmt.Sprintf("%s%d", swarmSyncName, i)
			for _, c := range []func(*sim.Process){
				func(p *sim.Process) { p.Open(name, flagsRead) },
				func(p *sim.Process) { p.Read(0, swarmPages*sim.PageSize) },
			} {
				if err := w.do(p, probeWithin, "read-back of "+name, c); err != nil {
					return n, err
				}
			}
			if err := syncedRead(p.p.Data, &f.synced, f.ids); err != nil {
				return n, fmt.Errorf("mount %d's read-back of %s: %w", m.k, name, err)
			}
			for _, id := range f.synced {
				if id > 0 {
					n++
				}
			}
			if err := w.do(p, probeWithin, "close of "+name, (*sim.Process).Close); err != nil {
				return n, err
			}
		}
	}
	return n, nil
}

// TestReviewSwarmReadsBackWhatFsyncAnswered is the swarm run with every synced page read back at its end.
func TestReviewSwarmReadsBackWhatFsyncAnswered(t *testing.T) {
	plant := flaggedPlant(t)
	seeds.Run(t, 0, 1, func(seed uint64) {
		w := newSwarmRun(t, seed, drawSwarm(seed), plant)
		err := w.run()
		t.Logf("MUT %d hits %d", core.Mut, core.MutHits)
		if err != nil {
			t.Fatalf("seed %d: the run itself: %v", seed, err)
		}
		if err := w.inv.Check(); err != nil {
			t.Fatalf("seed %d: LATE an invariant the run did not report: %v", seed, err)
		}
		if *reviewReadBack {
			n, err := w.readSynced()
			t.Logf("seed %d: %d synced pages read back", seed, n)
			if err != nil {
				t.Fatalf("seed %d: LATE: %v", seed, err)
			}
		}
	})
}
