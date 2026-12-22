package meta

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

func (r *hostRun) controlOf() int {
	for i, h := range r.hs {
		if !r.down[i] && h.Control() != nil {
			return i
		}
	}
	return -1
}

const never = ^core.Tick(0)

// tableAfter is how long until a node restarted now, which reports every second to the voter leading,
// gets a disk membership and a whole table; never for one it never got within limit.
func (r *hostRun) tableAfter(limit core.Tick) (member, table core.Tick) {
	member, table = never, never
	from := r.now
	for next := r.now; r.now < from+limit && table == never; r.run(raftshard.TickInterval) {
		if r.now < next {
			continue
		}
		next = r.now + 1_000_000
		for i := range r.hs {
			if r.down[i] || r.hs[i].Control() == nil {
				continue
			}
			r.sent = r.sent[:0]
			r.recvAt(i, hostNode, reportOf(r, 0))
			for _, a := range r.sent {
				switch _, k, _, _ := Peek(&a.Msg); k {
				case KindDisks:
					if member == never {
						member = r.now - from
					}
				case KindTable:
					if table == never {
						table = r.now - from
					}
				}
			}
		}
	}
	return member, table
}

// A leader whose lease lapsed while it still leads commits a table and sends no node its delta: a replica with no
// table takes the delta after epoch 0 as its first, so the lease must cover deltas as it does whole tables. The
// node still gets the table once the leases run again.
func TestALeaderPastItsLeaseSendsNoDelta(t *testing.T) {
	r := newHostGroup(t, 3)
	r.renewing = true
	l := -1
	for range 3_000 {
		if r.run(raftshard.TickInterval); r.controlOf() >= 0 {
			l = r.controlOf()
			break
		}
	}
	leased := func() bool {
		ctx := core.Context{Now: r.now, Raw: r.now, Pool: r.pool}
		return r.hs[l].leased(&ctx)
	}
	for range 100 {
		r.run(raftshard.TickInterval)
	}
	r.recvAt(l, hostNode, reportOf(r, 0))
	c := r.hs[l].Control()
	r.renewing = false
	for end := r.now + 10_000_000; leased() && r.now < end; {
		r.run(raftshard.TickInterval)
		if r.now%1_000_000 == 0 {
			r.recvAt(l, hostNode, reportOf(r, 0))
		}
	}
	was := c.Table().Epoch
	if err := c.SetPool(1, spec(1, 4), []chunkstore.Disk{{ID: 1, Node: hostNode.Node, Blocks: 1 << 20}}); err != nil {
		t.Fatal(err)
	}
	r.sent = r.sent[:0]
	for end := r.now + 500_000; r.now < end && c.Table().Epoch == was; {
		r.run(raftshard.TickInterval)
	}
	if c.Table().Epoch == was || leased() || r.hs[l].Control() != c {
		t.Fatalf("the leader past its lease committed no table: epoch %d after %d, leased %v", c.Table().Epoch, was, leased())
	}
	for _, a := range r.sent {
		if _, k, _, _ := Peek(&a.Msg); k == KindDelta || k == KindTable {
			t.Fatalf("a leader past its lease sends table %d as kind %#x", c.Table().Epoch, k)
		}
	}
	r.renewing = true
	r.run(8_000_000)
	if _, tb := r.tableAfter(20_000_000); tb == never {
		t.Fatal("the node never gets the table withheld")
	}
}
