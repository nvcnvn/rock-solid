package node

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// TestReviewSwarmNoticesALostSyncedWrite has every commit file lack a write an fsync answered, from the faults' half
// time on: the books say page 0 holds a write newer than any the file has. A run with a synced commit job must fail.
func TestReviewSwarmNoticesALostSyncedWrite(t *testing.T) {
	seeds.Run(t, 28, 1, func(seed uint64) {
		lost := 0
		w := newSwarmRun(t, seed, drawSwarm(seed), func(w *swarmRun) {
			if lost > 0 || !w.started || w.s.Time() < w.begun+swarmFor/2 {
				return
			}
			for i := range w.syncs {
				if f := &w.syncs[i]; f.synced[0] > 0 {
					f.synced[0], lost = 1<<31, lost+1
				}
			}
		})
		err := w.run()
		t.Logf("seed %d: %d files lack a synced write, %d fsyncs, %d reads checked, run: %v", seed, lost, w.syncsKept, w.syncReads, err != nil)
		if lost > 0 && err == nil {
			t.Errorf("seed %d: no read of the run misses it", seed)
		}
	})
}
