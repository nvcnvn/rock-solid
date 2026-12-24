package meta

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// reviewWait runs the owner for at most d of its clock, which each pass moves on by some 300 ms, node 4's connection held back in all but each
// every-th, and returns how long it took to ask session 2's eviction, 0 for not at all.
func reviewWait(o *owner, d core.Tick, every int) core.Tick {
	start := o.c.now
	for i := 1; o.c.now-start <= d; i++ {
		o.hold(4)
		if every > 0 && i%every == 0 {
			o.hold(0)
		}
		o.later(10_000)
		for _, id := range o.sv.Evictions(nil) {
			if id == 2 {
				return o.c.now - start
			}
		}
	}
	return 0
}

// A daemon that renews its session, lost what its re-registration waits for and has programs that go on writing is
// evicted in a bounded time though the owner's disk is busy. Its connection is drained again and again meanwhile
// (TestReviewShareOfTimeAWritingPeerIsCounted: 1 pass in 40 reads as not held), so its silence is proven.
func TestReviewAWedgedMountThatWritesToABusyDiskIsEvicted(t *testing.T) {
	for _, p := range []regPlants{{heldCounts: true}, {}} {
		o := newOwner(t, p)
		o.reg(RegOpen, 2)
		o.failover(p)
		o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 3, Live: []uint64{1, 2}, Nodes: []uint32{3, 4}})
		o.reg(RegReclaimed, 1)
		took := reviewWait(o, 6*SessionLease, 40)
		ra := o.ask(RegOpen, 1)
		t.Logf("heldCounts %v: evicted after %d (0: not in 6 leases); another mount's open is then answered %v", p.heldCounts, took, ra.Err)
		if took == 0 {
			t.Errorf("a wedged mount holds the grace period, and every other mount's open in the group, past 6 leases")
		}
	}
}

// A mount whose machine is gone leaves the grace period and a drain by its session's fence, however long the owner holds its
// connection back.
func TestReviewAFencedMountHeldBackEndsEveryWait(t *testing.T) {
	o := newOwner(t, regPlants{})
	o.reg(RegOpen, 2)
	o.unlink()
	o.failover(regPlants{})
	o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 3, Live: []uint64{1, 2}, Nodes: []uint32{3, 4}})
	o.reg(RegReclaimed, 1)
	if took := reviewWait(o, 2*SessionLease, 0); took != 0 {
		t.Fatalf("asked after %d", took)
	}
	o.table(chunkstore.SessionTable{Version: 2, Acked: 2, Next: 3, Live: []uint64{1}, Nodes: []uint32{3}})
	if !o.freed() {
		t.Fatal("the grace period did not end by the fence of the held mount")
	}

	o = newOwner(t, regPlants{})
	o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 3, Live: []uint64{1, 2}, Nodes: []uint32{3, 4}})
	o.reg(RegOpen, 2)
	o.cut(3, 3)
	o.purge()
	o.hold(4)
	o.later(2 * RecallTimeout)
	if ps := o.purge(); len(ps) != 0 {
		t.Fatal("purged before the drain")
	}
	o.table(chunkstore.SessionTable{Version: 2, Acked: 2, Next: 3, Live: []uint64{1}, Nodes: []uint32{3}})
	o.later(ReclaimGap)
	if ps := append(o.purge(), o.purge()...); len(ps) == 0 {
		t.Fatal("the drain did not end by the fence of the held mount")
	}
}

// The count of a session starts over with each ask alone: a table taken again does not touch it.
func TestReviewATableTakenAgainLeavesTheCount(t *testing.T) {
	tb := chunkstore.SessionTable{Version: 1, Acked: 1, Next: 3, Live: []uint64{1, 2}, Nodes: []uint32{3, 4}}
	o := newOwner(t, regPlants{})
	o.reg(RegOpen, 2)
	o.failover(regPlants{})
	o.table(tb)
	o.reg(RegReclaimed, 1)
	// next is how long until the next ask, with the table taken again on every pass.
	next := func() core.Tick {
		start := o.c.now
		for len(o.sv.Evictions(nil)) == 0 {
			o.later(10_000)
			o.table(tb)
			if o.c.now-start > 3*SessionLease {
				t.Fatal("no ask in 3 leases")
			}
		}
		return o.c.now - start
	}
	for range 3 {
		if d := next(); d < SessionLease*9/10 || d > SessionLease*11/10 {
			t.Fatalf("the next ask came after %d, not a lease", d)
		}
	}
}
