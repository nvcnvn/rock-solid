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

// unlistedRig has W reach disk 1 alone, unacknowledged. Interval 3, of disks 1 and 2, keeps it from there, and with served a table records it active and
// a client reads W. Else disk 1 never gets its list, so 3 never activates and nobody reads W. W's record rots on disk 1, which restarts.
func unlistedRig(t *testing.T, served bool, plant func(*replicaPlants)) (unfoundRig, *epochChecks) {
	t.Helper()
	c := newUnfoundRig(t, upAs(1), upAs(2), upAs(3))
	x := watchEpochs(c.rcluster, nil)
	c.inv = sim.Invariants{} // the test reads x's verdict itself
	c.plant(func(p *replicaPlants) { p.noRecovery = true; plant(p) })
	c.interval(2, 0, upAs(1), downAs(2), upAs(3))
	w := c.wOnPrimary()[0]
	c.drop = nil
	c.s.Partition(0, 2, false)
	c.s.Partition(1, 2, false)
	if served {
		c.interval(3, 0, upAs(1), upAs(2), downAs(3))
		c.reads("in interval 3", StatusOK, 8)
	} else {
		c.unsent(KindPersist, 2, 1)
		c.idles(3, upAs(2), upAs(1), downAs(3))
	}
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

// Disk 3, back, proves that no client heard OK for W, and no table records interval 3 active, so nobody read it either: the chunk goes back to X, the newest
// write that a client heard OK for, also after one more interval without disk 3 (#590). Where interval 3 served W, or the leader heard of it too late for it to
// serve, the chunk waits for a give-up with every disk up. So it always does for a peering that asks no table, and the seeded check says so.
func TestAWriteWhoseOnlyCopyWentGoesOnceNobodyReadIt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ served, more, late, unheard bool }{{}, {more: true}, {served: true}, {late: true}, {unheard: true}} {
		t.Run(fmt.Sprintf("%+v", tc), func(t *testing.T) {
			t.Parallel()
			c, x := unlistedRig(t, tc.served, func(p *replicaPlants) { p.recordedUnheard = tc.unheard })
			k := uint32(4)
			if tc.late {
				_, e := c.table.entry(pg0)
				e.Activated = 3
			}
			if tc.more {
				heldReplyTable(c.rcluster, k, true, upAs(2), upAs(1), downAs(3))
				c.runFor(100 * RetryAfter)
				c.reads("with W gone and disk 3 down", StatusUnfound, 0)
				k++
			}
			c.back(k)
			if err := x.errs[invWaitsForADisk]; (err != nil) != tc.unheard {
				t.Errorf("the seeded check: %v", err)
			}
			if !tc.served && !tc.late && !tc.unheard {
				c.reads("with every disk up", StatusOK, 7)
				return
			}
			c.reads("with every disk up", StatusUnfound, 0)
			c.giveUp(k + 1)
			c.untilActive()
			if tc.served { // Disk 1 still maps W over its bad block, and learns that no other disk has the block as it is asked for W.
				c.runFor(20 * RetryAfter)
				c.reads("given up once", StatusUnfound, 0)
				c.giveUp(k + 2)
				c.untilActive()
			}
			c.reads("given up", StatusOK, 7)
		})
	}
}

// Intervals 3 and 4, of disks 1 and 2, both keep W from disk 1. Both disks have decision 3, though the primary never hears so from disk 2, and disk 1 alone has 4. Disk 1 then loses
// W's record, and with it its say. No disk can tell 3 from an interval that served W, and none names decision 4, but no table records either active: the chunk goes back to X.
func TestAChunkGoesBackWhereNoTableRecordsAnInterval(t *testing.T) {
	t.Parallel()
	c := newUnfoundRig(t, upAs(1), upAs(2), upAs(3))
	watchEpochs(c.rcluster, nil)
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
	c.reads("with disk 1's record of W lost", StatusOK, 7)
}

// Interval 3 keeps W from disk 1's whole copy, but no disk stores that decision: disk 1, its primary, crashes first, and W rots there. Interval 4 keeps W in doubt, says
// that it was never served, and is recorded active. Disk 3 then proves that no client heard OK for W, and X is back. A decision nobody stored excuses no wait: the seeded check
// says so of a peering that keeps W for good.
func TestADecisionNobodyStoredExcusesNoWait(t *testing.T) {
	t.Parallel()
	for _, planted := range []bool{false, true} {
		c := newUnfoundRig(t, upAs(1), upAs(2), upAs(3))
		x := watchEpochs(c.rcluster, nil)
		c.inv = sim.Invariants{}
		c.plant(func(p *replicaPlants) { p.noRecovery = true })
		c.interval(2, 0, upAs(1), downAs(2), upAs(3))
		w := c.wOnPrimary()[0]
		c.drop = nil
		c.s.Partition(0, 2, false)
		c.s.Partition(1, 2, false)
		c.unsent(KindPersist, 1, 2)
		heldReplyTable(c.rcluster, 3, false, upAs(1), upAs(2), downAs(3))
		steps := func(what string, done func() bool) {
			for i := 0; !done(); i++ {
				if i > 1_000_000 || !c.step() {
					t.Fatal("never: ", what)
				}
			}
		}
		steps("interval 3 decided", func() bool {
			l := c.reps[0].leadIn(pg0, 3)
			return l != nil && l.peer != nil && l.peer.decided
		})
		x.decided(c.reps[0])
		c.s.Crash(0, func(int, int, core.LBA) bool { return false })
		c.rotRecord(0, w)
		c.noteRot(0, c.ch, 0, w.entry.Version)
		c.s.Restart(0)
		steps("disk 1 serves", func() bool { return c.s.Node(0).Up() && c.reps[0].Store().Serving() })
		c.drop = nil
		if ds := [2]uint32{c.reps[0].Store().Decided(testPool, 0, 1), c.reps[1].Store().Decided(testPool, 0, 1)}; ds != [2]uint32{2, 1} {
			t.Fatalf("disks 1 and 2 have decisions %v: the shape needs interval 3's on neither", ds)
		}
		c.interval(4, 0, upAs(1), upAs(2), downAs(3))
		c.reads("in interval 4", StatusUnfound, 0)
		c.plant(func(p *replicaPlants) { p.keptInDoubtForGood = planted })
		c.back(5)
		if err := x.errs[invWaitsForADisk]; (err != nil) != planted {
			t.Errorf("planted %v: the seeded check: %v", planted, err)
		}
		if !planted {
			c.reads("with every disk up", StatusOK, 7)
		}
	}
}
