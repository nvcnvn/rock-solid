package meta

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// #508: the leader's answer to a node's report says how much of a pool's grants stands for mounts it has not heard from.
// After a failover that is a whole buffer for each of three mounts, on disks with room for less, so the pool's writes wait
// and it is not Full, and statfs is told the room it has. A mount's part falls as it speaks, to nothing once it echoes a
// grant of this leader; the total counted falls as before. The part of one that is dead ends with its fence, acknowledged.
func TestTheLeaderSaysWhichGrantsAreForMountsItHasNotHeardFrom(t *testing.T) {
	r := newGrantRun(t, mib(4096), 0, 90, 3, mib(3200))
	want := func(when string, total, unheard uint64, mounts int, waits bool) {
		t.Helper()
		for r.settle(r.inputs()) {
		}
		var m Membership
		r.ctl.Membership(r.at(), &m, func(d *DiskEntry) (core.NodeID, bool) { return core.NodeID{Node: d.Node}, true })
		n, _ := r.ctl.Unheard(1)
		g := m.Grants[0]
		if g.Grant != total || g.Unheard != unheard || n != mounts || r.ctl.WritesWait(1) != waits {
			t.Fatalf("%s: the answer counts %v MiB, %v of them for %d mounts not heard from, writes wait %v; want %v, %v, %d, %v", when,
				inMiB([]uint64{g.Grant}), inMiB([]uint64{g.Unheard}), n, r.ctl.WritesWait(1), inMiB([]uint64{total}), inMiB([]uint64{unheard}), mounts, waits)
		}
		fig, cond, ok := r.ctl.Capacity(1)
		if !ok || cond.Full || g.Available != fig.Available || g.Available == 0 {
			t.Fatalf("%s: Full %v, available %d, sent as %d", when, cond.Full, fig.Available, g.Available)
		}
	}
	gs := r.rounds(3, []uint64{mib(20), mib(20), mib(20)}, make([]uint64, 3))
	equal(t, "before the failover", gs, []uint64{mib(20), mib(20), mib(20)})
	want("before the failover", mib(60), 0, 0, false)

	r.failover()
	r.hearAll()
	r.opened()
	r.fills()
	if _, _, ok := r.ctl.Capacity(1); ok || r.ctl.WritesWait(1) {
		t.Fatalf("before the new leader has each disk's fill of its own term: figures ready %v, writes wait %v", ok, r.ctl.WritesWait(1))
	}
	r.tick(FillCover)
	r.fills()
	r.tick(FillCover)
	r.fills()
	want("a new leader", mib(768), mib(768), 3, true)
	g := r.beat(0, PoolBeat{Ask: mib(20), Buffered: mib(5), Held: mib(20)})
	want("one mount's first heartbeat", mib(768), mib(768)-mib(20), 3, true)
	r.beat(1, PoolBeat{})
	want("another's, which holds nothing", mib(768), mib(768)-mib(20), 3, true)
	r.beat(0, PoolBeat{Ask: mib(20), Buffered: mib(5), Held: g})
	r.beat(1, PoolBeat{})
	want("both echoed", mib(256)+max(g, mib(5)), mib(256), 1, false)

	for r.tick(sec); !r.fenced(r.sess[2].id); r.tick(sec) {
		r.beat(0, PoolBeat{Buffered: mib(5)})
		r.beat(1, PoolBeat{})
		r.fills()
	}
	want("the dead mount's fence not acknowledged", mib(261), mib(256), 1, false)
	for n, nr := range r.reports {
		nr.Sessions = r.ctl.SessionTable().Version
		r.reports[n] = nr
	}
	r.fills()
	want("its fence acknowledged", mib(5), 0, 0, false)
}

// A pool that is full without what mounts not heard from may hold is Full, though one is not heard from: its writes do not wait.
func TestAFullPoolIsFullWhateverMountsAreNotHeardFrom(t *testing.T) {
	r := newGrantRun(t, mib(4096), 0, 90, 1, mib(1024))
	r.live[0] = mib(4096) * 90 / 100
	r.failover()
	r.hearAll()
	r.opened()
	r.tick(FillCover)
	r.fills()
	r.tick(FillCover)
	r.fills()
	for r.settle(r.inputs()) {
	}
	_, cond, ok := r.ctl.Capacity(1)
	if _, unheard := r.ctl.Unheard(1); !ok || !cond.Full || r.ctl.WritesWait(1) || unheard != WritebackBuffer {
		t.Fatalf("ready %v, %+v, writes wait %v, %d blocks for mounts not heard from", ok, cond, r.ctl.WritesWait(1), unheard)
	}
}

// What a mount said it holds or buffers is known, and once it echoed a grant of this leader nothing it is counted at stands for
// an earlier leader's, though the count is above its last grant and the one it says it holds: an answer that raised its grant
// was lost, and the next lowered it.
func TestWhatAMountSaidIsNotCountedAsNotHeardFrom(t *testing.T) {
	r := newGrantRun(t, mib(4096), 0, 90, 2, mib(1024))
	r.rounds(3, []uint64{mib(20), mib(20)}, []uint64{0, 0})
	r.failover()
	r.hearAll()
	r.opened()
	r.tick(FillCover)
	r.fills()
	r.tick(FillCover)
	r.fills()
	unheard := func(when string, mounts int, want uint64) {
		t.Helper()
		if n, blocks := r.ctl.Unheard(1); n != mounts || blocks != want {
			t.Errorf("%s: %d mounts not heard from hold back %d blocks, want %d and %d", when, n, blocks, mounts, want)
		}
	}
	r.beat(1, PoolBeat{Buffered: mib(30), Held: mib(20)})
	unheard("one mount's first heartbeat, 30 MiB buffered", 2, 2*WritebackBuffer-mib(30))
	r.beat(1, PoolBeat{Held: r.beat(1, PoolBeat{})})
	var g uint64
	for range 3 {
		g = r.beat(0, PoolBeat{Ask: mib(10), Held: g})
	}
	unheard("both echoed", 0, 0)
	if up := r.beat(0, PoolBeat{Ask: mib(20), Held: g}); up <= g {
		t.Fatalf("no raise: %d to %d", g, up)
	}
	r.beat(0, PoolBeat{Ask: mib(5), Held: g})
	unheard("a raise lost, then a cut", 0, 0)
}
