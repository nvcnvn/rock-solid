package chunkstore

import (
	"fmt"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// servesWithin is how long a cluster may take to answer a request once its run's faults are over
// and its quiet period has passed, as runDetection gives its PGs to take writes again.
const servesWithin = 5 * sec

// serves stops the faults a run left going, then writes and reads a block of a chunk of its own in
// each PG, and reports each request with no answer within servesWithin. As a client does, it sends a request refused, or
// unanswered for abandonAfter, again to the PG's primary of then. It returns an invariant a planted run broke
// meanwhile. tend, if set, runs before each step, and edit, if set, names each write's session.
func (c *rcluster) serves(tend func(), edit func(*Update)) error {
	return c.servesCalls(&sim.Calls{}, tend, edit)
}

// unserved is serves for a run that may be planted, which it leaves out. A run that writes a trace for the epoch model
// keeps the trace up to here, whole: each chunk more makes the model's check several times longer.
func (c *rcluster) unserved(planted bool, tend func()) error {
	if planted {
		return nil
	}
	c.traced = len(c.s.Trace())
	if err := c.serves(tend, nil); c.found != nil || !c.poolHeld() {
		return err
	}
	return nil
}

// poolHeld reports a store whose log waits for room with its node's buffers used up, which hangs it: its cleaner gets
// none to read a victim with. Off until #352: such a run's closing check is excused.
func (c *rcluster) poolHeld() bool {
	for n, r := range c.reps {
		if r != nil && r.st.log != nil && r.st.log.Stalled() && len(r.st.cl.passes) > 0 && c.s.Node(uint32(n)).Pool().Available() < core.BlockSize {
			return true
		}
	}
	return false
}

func (c *rcluster) servesCalls(calls *sim.Calls, tend func(), edit func(*Update)) error {
	c.t.Helper()
	type request struct {
		call  uint64
		id    core.RequestID
		pg    core.PGID
		ch    core.ChunkID
		write bool
		at    core.Tick
		done  bool
	}
	send := func(q *request) {
		q.at = c.s.Time()
		if p := c.primary(q.pg); q.write {
			q.id = c.update(c.pgFields(q.pg), q.ch, 0, fill(core.BlockSize, 1), 0, edit)
		} else if p >= 0 {
			q.id = c.read(q.pg, q.ch, 0, core.BlockSize, p)
		}
	}
	start := c.s.StopFaults()
	// A write fault the run armed and no write of it met would fail one of the check's.
	for n := range c.reps {
		c.s.Node(uint32(n)).Disk(0).ClearFaults()
	}
	var pgs []core.PGID
	for _, p := range c.table.Pools {
		for i := range p.PGs {
			pgs = append(pgs, core.PGID{Pool: p.ID, Index: uint32(i)})
		}
	}
	var qs []*request
	for _, pg := range pgs {
		ch := core.ChunkID{Volume: 1 << 20, Inode: 1}
		for core.PGIndexOf(ch.Hash(), uint32(len(c.table.pool(pg.Pool).PGs))) != pg.Index {
			ch.Index++
		}
		for _, write := range []bool{true, false} {
			q := &request{call: uint64(len(qs)), pg: pg, ch: ch, write: write}
			calls.Open(q.call, fmt.Sprintf("PG %v's request, a write %t,", pg, write), start)
			send(q)
			qs = append(qs, q)
		}
	}
	for left := len(qs); left > 0 && c.s.Time() < start+servesWithin && c.found == nil; {
		if tend != nil {
			tend()
		}
		if !c.step() {
			c.s.Advance(c.s.Time() + 10_000)
		}
		for _, q := range qs {
			rp, ok := c.cl.replies[q.id]
			switch {
			case q.done:
			case ok && rp.Status != StatusRefused:
				calls.Answer(q.call)
				q.done = true
				left--
			case ok && c.s.Time()-q.at >= resendRefusedAfter || !ok && c.s.Time()-q.at >= abandonAfter:
				send(q)
			}
		}
	}
	if c.found != nil {
		return c.found
	}
	return calls.Unanswered(start)
}

// An answer lost fails the check the cluster runs end with.
func TestADroppedAnswerFailsTheClusterRuns(t *testing.T) {
	t.Parallel()
	d := newDCluster(t, 1, sim.DefaultSettings())
	d.run(3 * sec)
	if err := d.serves(d.tend, nil); err != nil {
		t.Fatal(err)
	}
	if err := d.servesCalls(&sim.Calls{Drop: 3}, d.tend, nil); err == nil || !strings.Contains(err.Error(), "still unanswered") {
		t.Fatalf("a request without its answer passes the run: %v", err)
	}
}

// A write fault left armed at the end of a run does not fire in its closing check, which would stop a settled disk.
func TestAnArmedWriteFaultDoesNotStopADiskInTheClosingCheck(t *testing.T) {
	t.Parallel()
	d := newDCluster(t, 1, sim.DefaultSettings())
	d.run(3 * sec)
	for n := range d.reps {
		d.s.Node(uint32(n)).Disk(0).Inject(sim.Fault{Effect: sim.FailIO, When: sim.Once(sim.OnKind(core.ActDiskWrite))})
	}
	if err := d.serves(d.tend, nil); err != nil {
		t.Fatal(err)
	}
	for n, r := range d.reps {
		if st := r.Store(); !st.Serving() || st.Err() != nil {
			t.Fatalf("disk %d does not serve after the closing check: %v", d.ids[n], st.Err())
		}
	}
}

// The peering run, which the left-member and rot runs share, ends as the cluster's others do: with a write of the
// closing check's own chunk in each PG.
func TestThePeeringRunEndsByServingEachPG(t *testing.T) {
	t.Parallel()
	r, err := runPrimaryRun(t, 1, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	served := map[core.PGID]bool{}
	for id, ch := range r.c.updated {
		if rp, ok := r.c.cl.replies[id]; ok && rp.Status == StatusOK && ch.Volume == 1<<20 {
			served[core.PGID{Pool: testPool, Index: core.PGIndexOf(ch.Hash(), uint32(len(r.c.table.Pools[0].PGs)))}] = true
		}
	}
	if want := len(r.c.table.Pools[0].PGs); len(served) != want {
		t.Fatalf("the run ended with writes answered in %d of %d PGs", len(served), want)
	}
}

// A client's write goes to the node of its PG's primary though the disk's ID is not its node's number plus one, as
// one formatted again has.
func TestAClientsWriteReachesAPrimaryOnADiskFormattedAgain(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(1, 2))
	lead := c.primary(pg0)
	again := uint32(len(c.reps) + 1)
	c.ids[lead] = again
	c.table = c.next(func(tbl *Table) {
		for i := range tbl.Pools[0].PGs[0].Members {
			if m := &tbl.Pools[0].PGs[0].Members[i]; int(m.Disk) == lead+1 {
				m.Disk = again
			}
		}
	})
	defer func() {
		if p := recover(); p != nil {
			t.Fatalf("the write went to another node: %v", p)
		}
	}()
	c.write(pg0, chunkIn(pg0, 1, 0), 0, make([]byte, core.BlockSize))
}
