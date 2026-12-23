package node

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// heldStopped reports whether a disk the leader holds down by design (heldDown) keeps a PG from serving: its
// calls wait until placement refills the disk's member, degraded_refill_after from its mark.
func (w *swarmRun) heldStopped() bool {
	l := w.nodesRun.leader()
	if l < 0 {
		return false
	}
	c, now := w.vs[l].h.Control(), w.s.Node(uint32(l)+firstVoter).Context().Now
	return slices.ContainsFunc(c.Disks(), func(d meta.DiskEntry) bool {
		stopped, _ := c.Detector().Held(d.ID, now)
		return stopped && !d.Up && heldDown(c.Detector(), d.ID)
	})
}

// A node that goes down flap_count times is held down though it runs again, and the calls on its PGs wait for
// the refill of its disks: the run waits with them, and then asks each to return as ever.
func TestTheSwarmRunWaitsOutADiskHeldDown(t *testing.T) {
	d := swarmDraw{disk: runDisk{replicas: 2}, writeBack: swarmWriteBack}
	for i := range d.jobs {
		d.jobs[i] = jobSync
	}
	for i := range chunkstore.FlapCount {
		d.plan = append(d.plan, fault{at: 14_000_000 + core.Tick(i)*10_000_000, kind: faultStore, target: firstStore + 1, down: chunkstore.NodeDownAfter + 2*Interval})
	}
	w := newSwarmRun(t, 1, d, nil)
	if err := w.run(); err != nil {
		t.Fatal(err)
	}
	if w.waitedHeld < 20*Interval {
		t.Fatalf("the run waited %d for a disk held down, so its case never came", w.waitedHeld)
	}
}
