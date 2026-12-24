package meta

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// hold has the owner's loop hold back node's loop 0's connection, or no connection for 0.
func (o *owner) hold(node uint32) {
	o.sv.Unread = func(p core.NodeID) bool { return node != 0 && p == core.NodeID{Node: node} }
}

// A new owner whose loop holds back a mount's connection, as while it has no buffer for a chunk write
// the mount sent ahead of its re-registration, asks no eviction of the mount's session however long
// that lasts, and takes the re-registration once it reads the connection again (#529). A silent mount
// beside it is evicted a lease after the first ask all the same. An owner that counts the time it held
// the connection (neg-held-counts) evicts the live mount too.
func TestAnOwnerEvictsNoMountWhoseConnectionItHoldsBack(t *testing.T) {
	for _, p := range []regPlants{{}, {heldCounts: true}} {
		o := newOwner(t, p)
		o.reg(RegOpen, 2)
		o.unlink()
		o.failover(p)
		o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 4, Live: []uint64{1, 2, 3}, Nodes: []uint32{3, 4, 5}})
		o.reg(RegReclaimed, 1)
		o.hold(4)
		evicted := map[uint64]bool{}
		for range 6 {
			o.later(SessionLease / 2)
			for _, id := range o.sv.Evictions(nil) {
				evicted[id] = true
			}
		}
		if !evicted[3] || evicted[2] != p.heldCounts {
			t.Fatalf("with %+v, after three leases with node 4's connection held back, the owner asked to evict %v, want session 3, and 2 only with the plant", p, evicted)
		}
		if p.heldCounts {
			continue
		}
		o.hold(0)
		o.reg(RegReopen, 2)
		o.reg(RegReclaimed, 2)
		o.table(chunkstore.SessionTable{Version: 2, Acked: 2, Next: 4, Live: []uint64{1, 2}, Nodes: []uint32{3, 4}})
		if o.freed() || !o.sv.reg.open(inodeAt{o.c.n[o.l].s.group, 1, regFile}) {
			t.Fatal("session 2's open of the orphan was lost")
		}
		if o.reg(RegRelease, 2); !o.freed() {
			t.Fatal("the grace period did not end once session 2 re-registered and session 3 was fenced")
		}
	}
}

// A mount that never re-registers is still evicted though the owner holds its connection back every
// other half lease, once it was silent for a lease in all while the owner read it.
func TestASilentMountHeldBackNowAndThenIsEvicted(t *testing.T) {
	o := newOwner(t, regPlants{})
	o.reg(RegOpen, 2)
	o.unlink()
	o.failover(regPlants{})
	o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 3, Live: []uint64{1, 2}, Nodes: []uint32{3, 4}})
	o.reg(RegReclaimed, 1)
	for i, held := range []uint32{4, 0, 4, 0} {
		o.hold(held)
		o.later(SessionLease / 2)
		if got := o.sv.Evictions(nil); (len(got) == 1 && got[0] == 2) != (i == 3) {
			t.Fatalf("after %d half leases, every other one held back, the owner asked to evict %v, want 2 after 4 alone", i+1, got)
		}
	}
}

// An owner asks no eviction of a mount its drain waits for while it holds back the mount's connection,
// which the mount's answer shares with its chunk writes, and asks it recall_timeout after it reads
// the connection again if the mount stays silent.
func TestADrainEvictsNoMountWhoseConnectionItsOwnerHoldsBack(t *testing.T) {
	for _, p := range []regPlants{{}, {heldCounts: true}} {
		o := newOwner(t, p)
		o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 3, Live: []uint64{1, 2}, Nodes: []uint32{3, 4}})
		o.reg(RegOpen, 2)
		o.cut(3, 3)
		if ps := o.purge(); len(ps) != 0 {
			t.Fatalf("the purger sent %v before session 2 drained", ps)
		}
		o.later(ReclaimGap)
		o.hold(4)
		o.later(RecallTimeout)
		o.later(RecallTimeout)
		if got := o.sv.Evictions(nil); (len(got) != 0) != p.heldCounts {
			t.Fatalf("with %+v, holding node 4's connection back past recall_timeout, the owner asked to evict %v", p, got)
		}
		if p.heldCounts {
			continue
		}
		o.hold(0)
		o.later(RecallTimeout)
		if got := o.sv.Evictions(nil); len(got) != 1 || got[0] != 2 {
			t.Fatalf("recall_timeout after it read node 4's connection again, the owner asked to evict %v, want 2", got)
		}
	}
}
