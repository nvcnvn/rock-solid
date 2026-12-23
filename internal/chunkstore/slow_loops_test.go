package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// slowPeering makes each disk's loop take per for each chunk it reads for an answer to peering and each it persists of a
// missing list or activates a PG with, and three eighths of it for each it decides, as measured on an index of 300,000 chunks. A pass
// may take most at the most.
func (d *dcluster) slowPeering(per, most core.Tick) {
	c := d.rcluster
	listed, began, took := make([]uint64, len(c.reps)), make([]core.Tick, len(c.reps)), make([]core.Tick, len(c.reps))
	c.onPass = func(n int, acts []core.Action) {
		r := c.reps[n]
		cost := per * core.Tick(len(r.peerChunks))
		r.peerChunks = r.peerChunks[:0]
		for _, x := range c.notes[n] {
			switch x.Name {
			case trace.OutKept:
				cost += 3 * per / 8
			case trace.OutActivate:
				for i := range r.leads {
					if l := &r.leads[i]; pgField(l.pg) == x.Fields[0] {
						cost += per * core.Tick(len(l.kept))
					}
				}
			}
		}
		for _, q := range r.persists {
			if q.id <= listed[n] {
				continue
			}
			listed[n] = q.id
			for i := range r.st.ops {
				if o := &r.st.ops[i]; o.kind == opPersist && o.req.ID == q.id {
					cost += per * core.Tick(len(o.items))
				}
			}
		}
		if began[n] != c.s.Time() {
			began[n], took[n] = c.s.Time(), 0
		}
		if took[n] += cost; took[n] > most {
			d.t.Errorf("at %d a pass of disk %d takes %d of peering, more than %d", c.s.Time(), n+1, took[n], most)
		}
		if cost > 0 {
			c.s.Node(uint32(n)).Spend(c.loops[n].Loop, cost)
		}
	}
}

// A disk's loop reads, decides and logs for seconds in all when its node is back, and each PG peers again whenever a disk is
// marked down: the disk's heartbeats and answers must leave in between, or peering never ends (#490).
func TestPeeringOnASlowNodeEndsAfterARestart(t *testing.T) {
	seeds.Run(t, 0, 4, func(seed uint64) { slowRestart(t, seed, 10_000_000, seed%2 == 1) })
}

// slowRestart restarts disk 3's node, with a write to each chunk missed if behind, on loops that take whole for one member's
// answers. All PGs must be active and all disks up for good within four times that and 15 s.
func slowRestart(t *testing.T, seed uint64, whole core.Tick, behind bool) {
	const pgs, chunks = 32, 13
	per := whole / (pgs * chunks)
	d := newDClusterOf(t, pgs, seed, sim.DefaultSettings(), false, nil)
	c := d.rcluster
	c.sizes = peerSizes{page: 1, part: 3, window: 16, pgs: 4}
	for _, r := range c.reps {
		r.pager.peerSizes = c.sizes
	}
	fill := func(b byte) {
		for i := range uint32(pgs) {
			pg := core.PGID{Pool: testPool, Index: i}
			for k := range uint32(chunks) {
				id := c.write(pg, chunkIn(pg, pgs, k), 0, []byte{b})
				if c.until(id); c.cl.replies[id].Status != StatusOK {
					t.Fatalf("write %d to chunk %d of PG %d: %v", b, k, i, c.cl.replies[id].Status)
				}
			}
		}
	}
	fill(1)
	for id := range uint32(3) {
		d.faulty[id+1] = true
	}
	c.s.CrashFor(2, 60_000_000)
	if behind {
		d.run(20_000_000)
		fill(2)
	}
	for !c.s.Node(2).Up() {
		d.run(100_000)
	}
	c.inv.Register(invStepComes, c.stepComes)
	d.slowPeering(per, per*(chunks+1))
	healthy := func() bool {
		for id := range uint32(3) {
			if m, _ := d.mark(id + 1); m != MarkUp {
				return false
			}
		}
		return c.active()
	}
	from, since := c.s.Time(), core.Tick(0)
	for since == 0 || c.s.Time()-since < 15_000_000 {
		d.run(500_000)
		if !healthy() {
			since = 0
		} else if since == 0 {
			since = c.s.Time()
		}
		if since == 0 && c.s.Time()-from > 4*whole+15_000_000 {
			t.Fatalf("seed %d, behind %v: after %d the PGs still peer again and again, disks marked down %d times", seed, behind, c.s.Time()-from, d.marks())
		}
	}
}
