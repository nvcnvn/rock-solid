package chunkstore

import (
	"testing"
)

// Review readfloor-b3, item 2: a primary the next interval keeps, whose peering waits on a member,
// refuses a floor read for as long as it waits, as it answers no write meanwhile, and answers both
// once the member is back, it activates and its leases are granted again.
func TestAFloorReadWhilePeeringWaitsHasTheBoundAWriteHas(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.until(c.write(pg0, ch, 0, []byte{1}))
	c.settle()
	c.setSessions(SessionTable{Version: 9, Acked: 9, Next: 2, Live: []uint64{1}}, 0, 1, 2)
	c.settle()
	p := c.primary(pg0)
	for m := range c.reps {
		if m != p {
			c.s.Queue(uint32(m), uint32(p), 60_000_000)
		}
	}
	c.publish(c.next(func(t *Table) { mark(t, pg0, 3, MarkDown) }), false)
	c.runFor(100_000)
	l := c.reps[p].leads[c.reps[p].lead(pg0)]
	if l.active || !l.serving || l.asking {
		t.Fatalf("the kept primary: active %v serving %v asking %v", l.active, l.serving, l.asking)
	}
	w := c.update(c.pgFields(pg0), ch, 0, []byte{2}, 0, func(u *Update) { u.Floor = 9 })
	for range 30 {
		if rp, _ := c.floorRead(ch, 9, p); rp.Status != StatusRefused {
			t.Fatalf("a floor read while peering waits: %+v", rp)
		}
		if rp, ok := c.cl.replies[w]; ok && rp.Status == StatusOK {
			t.Fatalf("a write answered OK while peering waits: %+v", rp)
		}
		c.runFor(1_000_000)
	}
	for m := range c.reps {
		c.s.Queue(uint32(m), uint32(p), 0)
	}
	c.untilActive()
	c.settle()
	if rp := c.reply(w); rp.Status != StatusOK {
		t.Fatalf("the write once the primary activated: %+v", rp)
	}
	c.runFor(10_000_000)
	if rp, b := c.floorRead(ch, 9, p); rp.Status != StatusOK || b != 2 {
		t.Fatalf("a floor read once the primary activated: %+v byte %d", rp, b)
	}
}
