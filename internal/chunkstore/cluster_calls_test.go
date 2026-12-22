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
// each PG, and reports each request with no answer within servesWithin. As a client does, it sends a request refused, or unanswered for abandonAfter,
// again to the PG's primary of then. It returns an invariant a planted run broke meanwhile. tend, if set, runs before each step, and edit, if set, names
// each write's session.
func (c *rcluster) serves(tend func(), edit func(*Update)) error {
	return c.servesCalls(&sim.Calls{}, tend, edit)
}

// unserved is serves for a run whose trace the epoch model checks, which leaves out a run that
// writes one, as the model has no chunk beside the run's own, and a planted one.
func (c *rcluster) unserved(planted bool, tend func()) error {
	if planted || c.conforming {
		return nil
	}
	return c.serves(tend, nil)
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
