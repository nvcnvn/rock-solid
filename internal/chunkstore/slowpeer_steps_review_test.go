package chunkstore

import (
	"fmt"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/clock"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
	"github.com/nvcnvn/rock-solid/internal/trace"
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
				all := true
				for _, m := range e.Members {
					all = all && (m.Mark != MarkUp || contains(l.peer.acked, m.Disk))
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

func contains(ds []uint32, d uint32) bool {
	for _, x := range ds {
		if x == d {
			return true
		}
	}
	return false
}

// reviewClient writes to random chunks of every PG, up to pipe at once.
type reviewClient struct {
	dclient
	pgs, chunks uint32
}

func (rc *reviewClient) Next(ctx *core.Context, acts []core.Action) []core.Action {
	c := rc.c
	pg := core.PGID{Pool: testPool, Index: uint32(rc.rng.Below(uint64(rc.pgs)))}
	_, e := c.table.entry(pg)
	d, ok := e.primary()
	if !ok || c.node(d) < 0 {
		return acts
	}
	c.nextID++
	id := c.nextID
	rc.at[id] = c.s.Time()
	u := Update{Kind: KindWrite, ID: id, Oldest: sendOnceOldest(id), PG: c.pgFields(pg), Session: 1, Incarnation: 1, Chunk: chunkIn(pg, rc.pgs, uint32(rc.rng.Below(uint64(rc.chunks)))), Len: core.BlockSize}
	a := core.Action{Kind: core.ActNetSend, Peer: c.at(c.node(d))}
	a.Msg.Len = uint16(copy(a.Msg.Body[:], AppendUpdate(nil, &u)))
	buf, err := ctx.Pool.AllocZeroed(core.BlockSize)
	if err != nil {
		return acts
	}
	ctx.Pool.Bytes(buf)[0] = byte(id)
	a.Msg.Buf = buf
	c.cl.sent[id] = buf
	return append(acts, a)
}

// TestReviewStepsWhileThingsChange has loops busy with peering while nodes crash, stand still and rebuild their index and clients
// write and scrubs run: a step that is ready always has a pass coming, no invariant breaks, and once the faults end every PG is active, all
// disks are up and each PG takes a write.
func TestReviewStepsWhileThingsChange(t *testing.T) {
	seeds.Run(t, 0, 6, func(seed uint64) {
		// REVIEW_PGS is a power of two, as a pool's PG count is.
		pgs, chunks := reviewInt("REVIEW_PGS", 16), reviewInt("REVIEW_CHUNKS", 5)
		d := newDClusterOf(t, uint64(pgs), seed, sim.DefaultSettings(), false, scrubbing(20_000_000))
		c := d.rcluster
		c.sizes = peerSizes{page: 1, part: 2, window: 16, pgs: 4}
		for _, r := range c.reps {
			r.pager.peerSizes = c.sizes
		}
		c.inv.Register(invStepComes, c.stepComes)
		hist := c.record()
		rng := core.NewRand(seed ^ 0x57e9)
		cl := &reviewClient{dclient: dclient{c: c, rng: rng.Fork(), pipe: 4, at: map[core.RequestID]core.Tick{}}, pgs: uint32(pgs), chunks: uint32(chunks)}
		c.addClient(cl)
		d.run(3 * sec)
		for id := range uint32(3) {
			d.faulty[id+1] = true
		}
		whole := core.Tick(1+rng.Below(3)) * sec
		per := whole / core.Tick(pgs*chunks)
		d.slowPeering(per, 1<<40)
		var rebuilt [3]bool
		for range 6 {
			n := uint32(rng.Below(3))
			if node := c.s.Node(n); node.Up() && !node.Paused() {
				switch rng.Below(4) {
				case 0, 1:
					c.s.CrashFor(n, core.Tick(rng.Below(12))*sec)
				case 2:
					c.s.Pause(n, clock.PauseCounted, core.Tick(1+rng.Below(6))*sec, false)
				default:
					// A second failed check before a checkpoint stops the store, as it should.
					if c.reps[n].st.Serving() && !node.Busy(c.loops[n].Loop) && !rebuilt[n] {
						rebuilt[n] = true
						c.rebuildIndex(int(n))
					}
				}
			}
			d.run(core.Tick(rng.Below(uint64(5 * sec))))
		}
		cl.pipe = 0
		for from := c.s.Time(); ; d.run(sec) {
			up := c.active() && len(d.a.edits) == 0
			for id := range uint32(3) {
				m, _ := d.mark(id + 1)
				up = up && m == MarkUp && c.s.Node(id).Up()
			}
			if up {
				break
			}
			if c.s.Time()-from > 900*sec {
				t.Fatalf("seed %d: not healthy %d s after the last fault: %s", seed, (c.s.Time()-from)/sec, d.state())
			}
		}
		c.onPass = nil
		if err := d.serves(d.tend, nil); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		if err := c.heldWrites(nil); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		if err := hist.check(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		if cl.ok == 0 {
			t.Fatalf("seed %d: no write done", seed)
		}
	})
}

// TestReviewListsDurableInOnePass counts what one pass of a disk takes into its index once the log has it: each list whose last record is
// durable is applied and each of its chunks settled, which no step counts. Disk 3 missed a write to each of n chunks a PG.
func TestReviewListsDurableInOnePass(t *testing.T) {
	const pgs = 32
	for _, n := range []int{100, 1000, 5000} {
		for _, flush := range []core.Tick{1, 20} {
			c := returning(t, pgs, n, true)
			for i := range c.reps {
				c.s.Node(uint32(i)).Disk(0).SetSlow(uint64(flush))
			}
			lists, most, at := 0, 0, core.Tick(0)
			c.onPass = func(d int, _ []core.Action) {
				if d != 2 {
					return
				}
				if at != c.s.Time() {
					at, lists = c.s.Time(), 0
				}
				for _, x := range c.notes[d] {
					if x.Name == trace.OutPersisted {
						lists++
					}
				}
				most = max(most, lists)
			}
			c.publish(c.next(markAll(pgs, MarkUp)), true)
			if most > 1 {
				t.Errorf("%d chunks a PG, flush of %d ms: one pass takes %d lists, %d chunks, into the index and settles them", n, flush, most, most*n)
			}
		}
	}
}

func markAll(pgs uint32, m Mark) func(t *Table) {
	return func(t *Table) {
		for i := range pgs {
			mark(t, core.PGID{Pool: testPool, Index: i}, 3, m)
		}
	}
}

// returning is a cluster of pgs PGs of n chunks in the interval without disk 3, which missed a write to each if behind.
func returning(t *testing.T, pgs uint32, n int, behind bool) *rcluster {
	c := newRClusterWith(t, rtable(pgs, 2), sim.New(1, sim.DefaultSettings()), func(cfg *Config) { cfg.Check, cfg.Log.Check = false, false })
	c.inv = sim.Invariants{}
	c.sizes = defaultPeerSizes
	for _, r := range c.reps {
		r.pager.peerSizes = c.sizes
	}
	c.publish(c.next(markAll(pgs, MarkDown)), true)
	c.settle()
	for d, r := range c.reps {
		for i := range n * int(pgs) {
			v := uint64(1<<32 | 1)
			if behind && d != 2 {
				v = 2<<32 | 2
			}
			r.st.ix.putChunk(testPool, core.ChunkID{Volume: 1, Inode: core.InodeID(i + 1)}, Chunk{Version: v, Whole: v})
		}
	}
	return c
}

// TestReviewSmallClusterHealthy prints how long 3 disks with 32 PGs of 1,000 chunks take to be active again after a restart, by the
// simulated clock (round trips and passes) and by this machine's (the work).
func TestReviewSmallClusterHealthy(t *testing.T) {
	const pgs = 32
	for _, behind := range []bool{false, true} {
		c := returning(t, pgs, reviewInt("REVIEW_N", 1000), behind)
		m := meter(c)
		from, wall := c.s.Time(), time.Now()
		c.publish(c.next(markAll(pgs, MarkUp)), true)
		fmt.Printf("behind %v: all %d PGs active after %d us simulated, %v of work\n%s", behind, pgs, c.s.Time()-from, time.Since(wall).Round(time.Millisecond), m)
	}
}

// TestReviewSettlingCost times copies, which tryActivate calls for each chunk with a gated version, before it takes a step.
func TestReviewSettlingCost(t *testing.T) {
	e := &PGEntry{Interval: 3, Members: []Member{{Disk: 1}, {Disk: 2}, {Disk: 3}}}
	const listed, gated = 100_000, 1000
	replies := []peerReply{{disk: 1}, {disk: 2}, {disk: 3}}
	for i := range listed {
		replies[0].list = append(replies[0].list, ChunkVersion{Chunk: core.ChunkID{Volume: 1, Inode: core.InodeID(i)}, Version: 1})
	}
	from, n := time.Now(), 0
	for i := range gated {
		n += copies(e, replies, core.ChunkID{Volume: 1, Inode: core.InodeID(i * listed / gated)})
	}
	fmt.Printf("%d gated chunks beside a list of %d: %v in copies alone (%d)\n", gated, listed, time.Since(from).Round(time.Millisecond), n)
}

// A list that waits for its pass, and a decision that does, end with their interval and with the index's rebuild.
func TestReviewWaitingStepsEndWithTheirInterval(t *testing.T) {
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
	next()
	if n := len(c.reps[1].pager.lists); n > 0 {
		t.Fatalf("%d lists of the interval before wait", n)
	}
	c.onEvent = nil
	c.untilActive()
	if got := c.readNow(pg0, chunkIn(pg0, 4, 0), 0, 1); got[0] != 1 {
		t.Fatalf("read %v", got)
	}
}

// TestReviewTableDuringRecovery times the pass that takes a new table while every chunk of the disk's PGs waits for recovery: it
// uncovers each chunk of each PG it leads, all PGs in one pass.
func TestReviewTableDuringRecovery(t *testing.T) {
	const pgs = 32
	n := reviewInt("REVIEW_N", 3000)
	c := returning(t, pgs, n, true)
	c.replicaPlants.noRecovery = true
	for _, r := range c.reps {
		r.plant.noRecovery = true
	}
	c.publish(c.next(markAll(pgs, MarkUp)), true)
	tbl := c.next(markAll(pgs, MarkDown))
	var longest time.Duration
	for d := range 2 {
		c.call(d, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
			from := time.Now()
			r.SetTable(ctx, tbl, out)
			longest = max(longest, time.Since(from))
		})
	}
	fmt.Printf("%d PGs of %d chunks to recover: a new table takes a pass of %v\n", pgs, n, longest.Round(100*time.Microsecond))
}

// Of two lists that wait, the pass that persists one has the next pass come at once for the other.
func TestReviewEachWaitingListHasAPass(t *testing.T) {
	c := newRCluster(t, rtable(4, 2))
	c.settle()
	r := c.reps[1]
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

// state is what each disk and each PG not active waits for.
func (d *dcluster) state() string {
	c, b := d.rcluster, ""
	for n, r := range c.reps {
		m, since := d.mark(c.ids[n])
		b += fmt.Sprintf("disk %d mark %v since %d, node up %v paused %v, serving %v err %v, asks %d lists %d persists %d timer %d now %d; ", n+1, m, since, c.s.Node(uint32(n)).Up(), c.s.Node(uint32(n)).Paused(),
			r.st.Serving(), r.st.Err(), len(r.pager.asks), len(r.pager.lists), len(r.persists), r.peerAt, c.s.Node(uint32(n)).Context().Now)
		for i := range r.leads {
			if l := &r.leads[i]; !l.active {
				b += fmt.Sprintf("PG %d interval %d asking %v", l.pg.Index, l.interval, l.asking)
				if p := l.peer; p != nil {
					b += fmt.Sprintf(" heard %v decided %v acked %v gathers %d unsettled %d", p.heard, p.decided, p.acked, len(p.gathers), len(r.Unsettled(l.pg, nil)))
				}
				b += "; "
			}
		}
	}
	return fmt.Sprintf("%d marks, all PGs active %v, edits %d; %s", d.marks(), c.active(), len(d.a.edits), b)
}
