package chunkstore

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

const invStepComes = "a step of peering that waits for its pass has one coming at once"

// stepComes checks that a replica with a step of peering ready has its timer due by the pass after its last one.
func (c *rcluster) stepComes() error {
	for n, r := range c.reps {
		node := c.s.Node(uint32(n))
		if r == nil || !node.Up() || node.Paused() || !r.st.Serving() {
			continue
		}
		what := ""
		if len(r.pager.lists) > 0 {
			what = "a whole list"
		}
		if len(r.pager.asks) > 0 && r.pager.stepAt == node.Context().Now {
			what = "a page asked for and not looked at"
		}
		for i := range r.leads {
			l := &r.leads[i]
			if l.active || l.asking || l.peer == nil {
				continue
			}
			_, e := r.table.entry(l.pg)
			switch {
			case l.peer.heard && !l.peer.decided:
				what = fmt.Sprintf("PG %v's decision", l.pg)
			case l.peer.decided && len(r.Unsettled(l.pg, nil)) == 0:
				all := !l.peer.told || e.Activated >= l.interval
				for _, m := range e.Members {
					all = all && (m.Mark != MarkUp || slices.Contains(l.peer.acked, m.Disk))
				}
				if all {
					what = fmt.Sprintf("PG %v's activation", l.pg)
				}
			}
		}
		if now := node.Context().Now; what != "" && !node.Busy(c.loops[n].Loop) && (r.peerAt == 0 || r.peerAt > now+1) {
			return factsf(sim.Facts{Nodes: []int{n}}, "disk %d has %s to do and its timer at %d, now %d", n+1, what, r.peerAt, now)
		}
	}
	return nil
}

// A list that waits for its pass, and a decision that does, end with their interval and with the index's rebuild.
func TestWaitingStepsEndWithTheirInterval(t *testing.T) {
	c := newRCluster(t, rtable(4, 2))
	c.write(pg0, chunkIn(pg0, 4, 0), 0, []byte{1})
	c.settle()
	next := func() {
		_, e := c.table.entry(pg0)
		c.publish(c.next(func(t *Table) { setInterval(t, pg0, e.Interval+1) }), false)
	}
	reach := func(what string, f func() bool) {
		t.Helper()
		for i := 0; !f(); i++ {
			if i > 100_000 || !c.step() {
				t.Fatalf("never reached %s", what)
			}
		}
	}
	// A step already taken in the pass leaves what a message brings to disk waiting.
	hold := func(disk int) {
		c.onEvent = func(d int, ev *core.Event, done bool) {
			if d == disk && ev.Kind == core.EvNetRecv && !done {
				c.reps[d].pager.stepAt = c.s.Node(uint32(d)).Context().Now
			}
		}
	}
	hold(0)
	next()
	reach("a decision that waits", func() bool { l := c.reps[0].leads[0]; return l.peer != nil && l.peer.heard && !l.peer.decided })
	was := c.reps[0].leads[0].peer
	next()
	if l := c.reps[0].leads[0]; l.peer == was || l.peer != nil && l.peer.heard {
		t.Fatal("a decision of the interval before still waits")
	}
	hold(1)
	reach("a list that waits", func() bool { return len(c.reps[1].pager.lists) > 0 })
	c.reps[1].pager.parts = []listParts{{epoch: c.table.Epoch, pg: pg0, interval: c.reps[1].pager.lists[0].interval, next: 1}}
	next()
	if n := len(c.reps[1].pager.lists) + len(c.reps[1].pager.parts); n > 0 {
		t.Fatalf("%d lists of the interval before wait, whole or in part", n)
	}
	reach("a second list that waits", func() bool { return len(c.reps[1].pager.lists) > 0 })
	run := c.reps[1].run
	c.rebuildIndex(1)
	reach("a new run of disk 2's store", func() bool { return c.reps[1].run != run })
	if n := len(c.reps[1].pager.lists); n > 0 {
		t.Fatalf("%d lists made from what the store answered before the rebuild wait", n)
	}
	c.onEvent = nil
	next()
	c.untilActive()
	if got := c.readNow(pg0, chunkIn(pg0, 4, 0), 0, 1); got[0] != 1 {
		t.Fatalf("read %v", got)
	}
}

// Of two lists that wait, the pass that persists one has the next pass come at once for the other.
func TestEachWaitingListHasAPass(t *testing.T) {
	c := newRCluster(t, rtable(4, 2))
	c.settle()
	r := c.reps[1]
	r.heard = nil
	for i := range uint32(2) {
		r.pager.lists = append(r.pager.lists, listParts{peer: r.addr(1), id: core.RequestID(i + 1), pg: core.PGID{Pool: testPool, Index: i}, interval: 1})
	}
	var now core.Tick
	c.call(1, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { now = ctx.Now; r.drain(ctx, out) })
	if len(r.pager.lists) != 1 || r.peerAt == 0 || r.peerAt > now+1 {
		t.Fatalf("%d lists wait after a pass at %d, the next pass at %d", len(r.pager.lists), now, r.peerAt)
	}
	c.runFor(100)
	if len(r.pager.lists) != 0 {
		t.Fatal("the second list still waits")
	}
}

// A list that waits as its disk hears a newer peering of its interval is dropped.
func TestAListThatWaitsBehindANewerPeeringIsDropped(t *testing.T) {
	c := newRCluster(t, rtable(4, 2))
	c.settle()
	c.call(1, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
		old, newer := peeringID{r.addr(1), 1}, peeringID{r.addr(1), 2}
		r.pager.lists = []listParts{{peer: old.peer, id: old.id, pg: pg0, interval: 1}}
		r.heard = []heardPeerings{{pgInterval: pgInterval{pg0, 1}, ids: []peeringID{old, newer}}}
		if r.persistWhole(ctx, out); len(r.pager.lists) > 0 || len(r.persists) > 0 {
			t.Fatalf("%d lists wait and %d are persisted of a peering older than the newest heard", len(r.pager.lists), len(r.persists))
		}
	})
}

// A page asked for and the primary's own list, which find the pass's step taken, leave the pass to it and have the next.
func TestWhatFindsTheStepTakenHasTheNextPass(t *testing.T) {
	for _, tc := range []struct {
		name  string
		disk  int
		set   func(r *Replica)
		waits func(r *Replica) bool
	}{
		{"a page", 1, func(r *Replica) {
			r.queueAsk(peerAsk{peer: r.addr(1), id: 1, epoch: r.table.Epoch, pg: pg0, interval: 1, disk: 2})
		}, func(r *Replica) bool { return len(r.pager.asks) == 1 }},
		{"the primary's own list", 0, func(r *Replica) {
			l := &r.leads[r.lead(pg0)]
			l.active, l.peer, r.pager.due = false, &peering{id: 1, decided: true, replies: []peerReply{{disk: 1}}}, true
		}, func(r *Replica) bool { return len(r.persists) == 0 }},
	} {
		c := newRCluster(t, rtable(4, 2))
		c.settle()
		c.call(tc.disk, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
			tc.set(r)
			r.pager.stepAt = ctx.Now
			r.drain(ctx, out)
			if !tc.waits(r) || r.peerAt == 0 || r.peerAt > ctx.Now+1 {
				t.Errorf("%s: waits %v at %d, the next pass at %d", tc.name, tc.waits(r), ctx.Now, r.peerAt)
			}
		})
	}
}

// A decision's cost grows with the PG's chunks, not with their square: eight times the chunks take about eight times as long, where a scan
// of the member's images for each chunk it missed a write to takes 64 times.
func TestADecisionGrowsWithItsChunks(t *testing.T) {
	e := &PGEntry{Interval: 3, Activated: 2, Members: []Member{{Disk: 1}, {Disk: 2}, {Disk: 3}},
		Past: []PastInterval{{Interval: 2, MinLive: 2, Members: []Member{{Disk: 1}, {Disk: 2}, {Disk: 3, Mark: MarkDown}}}}}
	decide := func(n int) time.Duration {
		replies := []peerReply{{disk: 1, decided: 2}, {disk: 2, decided: 2}, {disk: 3, decided: 1}}
		for d := range replies {
			v := uint64(2<<32 | 2)
			if d == 2 {
				v = 1<<32 | 1
			}
			for i := range n {
				c := core.ChunkID{Volume: 1, Inode: core.InodeID(i + 1)}
				replies[d].chunks = append(replies[d].chunks, ChunkPeer{Chunk: c, Whole: v, Logged: v})
				replies[d].images = append(replies[d].images, ChunkVersion{Chunk: c, Version: v})
			}
		}
		best := time.Hour
		for range 3 {
			from := time.Now()
			_, kept := keep(e, replies, nil, nil, replicaPlants{})
			best = min(best, time.Since(from))
			if len(kept) != n || len(replies[2].list) != n {
				t.Fatalf("kept %d of %d chunks, disk 3 listed for %d", len(kept), n, len(replies[2].list))
			}
			for d := range replies {
				replies[d].list = nil
			}
		}
		return best
	}
	small, large := decide(4000), decide(32000)
	if large > 20*small {
		t.Fatalf("deciding 4,000 chunks takes %v and 32,000 takes %v, %d times as long", small, large, large/small)
	}
}
