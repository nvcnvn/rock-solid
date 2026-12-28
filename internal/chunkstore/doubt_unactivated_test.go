package chunkstore

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// unsent has disk n's node send disk to's no message of kind, beside what the rig drops already.
func (c unfoundRig) unsent(kind Kind, from, to uint32) {
	was := c.drop
	c.drop = func(n int, a *core.Action) bool {
		return was != nil && was(n, a) || uint32(n) == from-1 && a.Kind == core.ActNetSend && a.Peer.Node == to-1 && a.Msg.Len >= headSize && Kind(a.Msg.Body[1]) == kind
	}
}

// idles starts interval k and runs it for a while: it must not activate.
func (c unfoundRig) idles(k uint32, members ...Member) {
	c.t.Helper()
	heldReplyTable(c.rcluster, k, false, members...)
	c.runFor(40 * RetryAfter)
	if c.active() {
		c.t.Fatalf("interval %d activated", k)
	}
}

// unlistedRig has W reach disk 1 alone, unacknowledged. Interval 3, of disks 1 and 2, keeps it from there. Disk 1 never gets its list,
// so 3 never activates and nobody reads W, unless served: then 3 activates and a client reads W, though no table records that. W's record rots on disk 1, which restarts.
func unlistedRig(t *testing.T, served bool) (unfoundRig, *epochChecks) {
	t.Helper()
	c := newUnfoundRig(t, upAs(1), upAs(2), upAs(3))
	x := watchEpochs(c.rcluster, nil)
	c.inv = sim.Invariants{} // the test reads x's verdict itself
	c.plant(func(p *replicaPlants) { p.noRecovery = true })
	c.interval(2, 0, upAs(1), downAs(2), upAs(3))
	w := c.wOnPrimary()[0]
	c.drop = nil
	c.s.Partition(0, 2, false)
	c.s.Partition(1, 2, false)
	if served {
		heldReplyTable(c.rcluster, 3, false, upAs(1), upAs(2), downAs(3))
		c.untilActive()
		c.reads("in interval 3", StatusOK, 8)
	} else {
		c.unsent(KindPersist, 2, 1)
		c.idles(3, upAs(2), upAs(1), downAs(3))
	}
	c.activations = nil
	c.rotRecord(0, w)
	c.noteRot(0, c.ch, 0, w.entry.Version)
	c.restart(1)
	c.drop = nil
	return c, x
}

// back brings disk 3 back in interval k, with every disk up.
func (c unfoundRig) back(k uint32) {
	c.s.Heal(0, 2)
	c.s.Heal(1, 2)
	c.plant(func(p *replicaPlants) { p.noRecovery = false })
	heldReplyTable(c.rcluster, k, true, upAs(2), upAs(1), upAs(3))
	c.runFor(100 * RetryAfter)
}

// A stated limit (#590): disk 3, back, proves that no client heard OK for W, but nothing that peering may trust says that none read it, so the chunk waits with every disk up,
// also through one more interval, and the seeded check lets it. Interval 3 never activated: disk 1, which was up in it, names an older decision, but so would a disk that
// forgot its newest one (#587). Served, a client did read W. A give-up brings back X, the newest write that a client heard OK for.
func TestAWriteWhoseOnlyCopyWentWaitsForAGiveUp(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ served, more bool }{{}, {more: true}, {served: true}} {
		t.Run(fmt.Sprintf("%+v", tc), func(t *testing.T) {
			t.Parallel()
			c, x := unlistedRig(t, tc.served)
			k := uint32(4)
			if tc.more {
				heldReplyTable(c.rcluster, k, true, upAs(2), upAs(1), downAs(3))
				c.runFor(100 * RetryAfter)
				c.reads("with W gone and disk 3 down", StatusUnfound, 0)
				k++
			}
			c.back(k)
			c.reads("with every disk up", StatusUnfound, 0)
			if err := x.errs[invWaitsForADisk]; err != nil {
				t.Error(err)
			}
			if tc.served {
				return // disk 1 still maps W, over its bad block
			}
			c.giveUp(k + 1)
			c.untilActive()
			c.reads("given up", StatusOK, 7)
		})
	}
}

// Intervals 3 and 4, of disks 1 and 2, both keep W from disk 1. Both disks have decision 3, though the primary never hears so from disk 2, and disk 1 alone has 4. Disk 1 then loses
// W's record, and with it its say. No reply names decision 4, and none tells 3 from an interval that served W: the chunk waits, and the seeded check lets it.
func TestAChunkWaitsWhereAnOlderIntervalMayHaveServedIt(t *testing.T) {
	t.Parallel()
	c := newUnfoundRig(t, upAs(1), upAs(2), upAs(3))
	x := watchEpochs(c.rcluster, nil)
	c.plant(func(p *replicaPlants) { p.noRecovery = true })
	c.interval(2, 0, upAs(1), downAs(2), upAs(3))
	top := Extent{Header: c.wOnPrimary()[0].lba}
	c.drop = nil
	c.s.Partition(0, 2, false)
	c.s.Partition(1, 2, false)
	c.unsent(KindPersistAck, 2, 1)
	c.idles(3, upAs(1), upAs(2), downAs(3))
	c.drop = nil
	c.unsent(KindPersist, 1, 2)
	c.idles(4, upAs(1), upAs(2), downAs(3))
	c.loseTop(1, top)
	c.restart(1)
	c.drop = nil
	c.back(5)
	c.reads("with disk 1's record of W lost", StatusUnfound, 0)
	if err := x.errs[invWaitsForADisk]; err != nil {
		t.Error(err)
	}
}
