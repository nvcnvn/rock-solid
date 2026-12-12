package meta

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// A new owner stopped past its leader lease, as a SIGSTOP holds its process, just after it took the
// group from a failover while a mount was cut off from it, counts no lease over its stop: it asks
// no eviction as it runs again, past its leader lease or under it, so the mount, which hears its
// first ask then, re-registers in time and keeps its open of the orphan (#127).
func TestAnOwnerThatStoodStillAsksNoEvictionBeforeALeaseOfAsks(t *testing.T) {
	o := newOwner(t, regPlants{})
	o.reg(RegOpen, 2)
	o.unlink()
	o.failover(regPlants{})
	o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 3, Live: []uint64{1, 2}, Nodes: []uint32{3, 4}})
	o.reg(RegReclaimed, 1)
	o.later(ReclaimGap)
	o.c.now += 2 * SessionLease
	o.step(func(*core.Context, *Output) {})
	if got := o.sv.Evictions(nil); len(got) != 0 {
		t.Fatalf("an owner past its lease asked to evict sessions %v", got)
	}
	o.later(SessionLease / 2)
	if got := o.asked(); len(got) != 1 || got[0] != 2 {
		t.Fatalf("the owner running again asked sessions %v to re-register, want 2", got)
	}
	o.reg(RegReopen, 2)
	o.reg(RegReclaimed, 2)
	o.later(SessionLease)
	if got := o.sv.Evictions(nil); len(got) != 0 {
		t.Fatalf("the owner asked to evict sessions %v, which it had asked to re-register for half a lease since it stood still", got)
	}
	if o.freed() || !o.sv.reg.open(inodeAt{o.c.n[o.l].s.group, 1, regFile}) {
		t.Fatal("session 2's open of the orphan was lost after the owner stood still")
	}
}

// A new owner that stood still past its leader lease still evicts a mount that never answers, once
// it has waited a session lease under its lease again, and not as it runs again.
func TestADeadMountIsEvictedAfterTheOwnerStoodStill(t *testing.T) {
	o := newOwner(t, regPlants{})
	o.reg(RegOpen, 2)
	o.unlink()
	o.failover(regPlants{})
	o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 3, Live: []uint64{1, 2}, Nodes: []uint32{3, 4}})
	o.reg(RegReclaimed, 1)
	o.later(ReclaimGap)
	o.c.now += 2 * SessionLease
	o.step(func(*core.Context, *Output) {})
	o.later(0)
	if got := o.sv.Evictions(nil); len(got) != 0 {
		t.Fatalf("the owner asked to evict sessions %v as it ran again", got)
	}
	o.later(SessionLease)
	if got := o.sv.Evictions(nil); len(got) != 1 || got[0] != 2 {
		t.Fatalf("a session lease under its lease after it stood still, the owner asked to evict sessions %v, want 2", got)
	}
}

// A new owner whose leader lease lapses for an instant every half session lease, as when the one
// follower it has besides a dead replica restarts, still evicts a mount that never answers once it
// has held its lease for a session lease in all.
func TestAFlappingLeaderLeaseStillEvictsADeadMount(t *testing.T) {
	o := newOwner(t, regPlants{})
	o.reg(RegOpen, 2)
	o.unlink()
	o.failover(regPlants{})
	o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 3, Live: []uint64{1, 2}, Nodes: []uint32{3, 4}})
	o.reg(RegReclaimed, 1)
	var got []uint64
	for range 8 {
		o.later(SessionLease / 2)
		got = o.sv.Evictions(got)
		o.c.n[o.l].holder.Resumed()
		o.step(func(*core.Context, *Output) {})
	}
	if len(got) == 0 {
		t.Fatal("over 4 session leases under its leader lease, lapsing an instant every half lease, the owner never asked to evict session 2")
	}
}

// A new owner whose CLOCK_BOOTTIME a time daemon runs a tenth faster than CLOCK_MONOTONIC_RAW
// evicts a mount that never answers only once a session lease has run on both clocks, as a lease
// counted across nodes waits for the slower.
func TestAnOwnerEvictsOnlyOnceTheLeaseRanOnBothClocks(t *testing.T) {
	o := newOwner(t, regPlants{})
	o.reg(RegOpen, 2)
	o.unlink()
	o.failover(regPlants{})
	o.c.slowFrom = o.c.now
	o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 3, Live: []uint64{1, 2}, Nodes: []uint32{3, 4}})
	o.reg(RegReclaimed, 1)
	o.later(SessionLease)
	if got := o.sv.Evictions(nil); len(got) != 0 {
		t.Fatalf("a session lease on CLOCK_BOOTTIME alone, the owner asked to evict sessions %v", got)
	}
	o.later(SessionLease / 5)
	if got := o.sv.Evictions(nil); len(got) != 1 || got[0] != 2 {
		t.Fatalf("a session lease on both clocks, the owner asked to evict sessions %v, want 2", got)
	}
}

// An owner stopped past recall_timeout while a drain waits on a running mount asks no eviction as
// it runs again: as in its grace period, it may have a successor the mount drained for, or, with
// none, the mount hears its first ask only now. Here the mount answers the first ask after.
func TestAnOwnerThatStoodStillPastRecallAsksNoDrainEviction(t *testing.T) {
	o := newOwner(t, regPlants{})
	o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 3, Live: []uint64{1, 2}, Nodes: []uint32{3, 4}})
	o.reg(RegOpen, 2)
	a, b := regAttr, regAttr
	b.Size, b.AllocEnd = 3, 0
	if err := o.fs.SetAttr(regFile, &a, &b, nil); err != nil {
		t.Fatal(err)
	}
	o.c.txn(o.l, o.fs.Txn, 3)
	o.c.settle()
	if ps := o.purge(); len(ps) != 0 {
		t.Fatalf("the purger sent %v before session 2 drained", ps)
	}
	o.later(ReclaimGap)
	if got := o.drains(); len(got) != 1 || got[0] != 2 {
		t.Fatalf("the owner asked sessions %v to drain the file, want 2", got)
	}
	o.c.now += RecallTimeout
	o.step(func(*core.Context, *Output) {})
	if got := o.sv.Evictions(nil); len(got) != 0 {
		t.Fatalf("an owner past its leader lease, run again after recall_timeout stood still, asked to evict sessions %v", got)
	}
	o.later(ReclaimGap)
	if got := o.sv.Evictions(nil); len(got) != 0 {
		t.Fatalf("the owner asked to evict sessions %v at its first pass under its lease after it stood still", got)
	}
	o.reg(RegDrained, 2)
	if ps := o.purge(); len(ps) != 1 {
		t.Fatalf("once drained, the purger sent %+v, want one punch", ps)
	}
}
