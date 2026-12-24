package chunkstore

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A restart brings back a refill a later decision dropped, for the epoch model's RecoverReplay under a later listing:
//  1. Disk 2 alone takes the second write while the others are down; back, they list it, and disk 1, the primary, logs its
//     refill, which stays gated as disk 3's copy never arrives.
//  2. Disk 1 is down for the third write, which the others take, and leads again: that decision lists the third write
//     there, and the store drops the refill.
//  3. Disk 1 restarts before any refill of the third: its replay maps the second write whole, and lists the third over it.
//
// Peering alone then, it keeps the third write and answers a read unfound; with the others back it serves the third.
func TestConformScriptedReplayedRefill(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(1, 1))
	c.conformBegin()
	ch, key := chunkIn(pg0, 1, 0), PoolChunk{testPool, chunkIn(pg0, 1, 0)}
	down := func(wait bool, disks ...uint32) {
		ms := []Member{{Disk: 1}, {Disk: 2}, {Disk: 3}}
		for _, d := range disks {
			ms[d-1].Mark = MarkDown
		}
		c.publish(c.next(members(ms...)), wait)
	}
	write := func(b byte) {
		id := c.write(pg0, ch, 0, bytes.Repeat([]byte{b}, core.BlockSize))
		c.until(id)
		if rp := c.reply(id); rp.Status != StatusOK {
			t.Fatalf("write %d answered %+v", b, rp)
		}
	}
	until := func(what string, ok func() bool) {
		for i := 0; !ok(); i++ {
			if i > 1_000_000 || !c.step() {
				t.Fatalf("disk 1 is never %s", what)
			}
		}
	}
	leads := func() bool {
		l := c.reps[0].lead(pg0)
		return l >= 0 && c.reps[0].leads[l].interval == c.table.Pools[0].PGs[0].Interval && c.reps[0].leads[l].active
	}
	write(7)
	down(true, 1)
	down(true, 1, 3)
	write(8)
	second := c.newest(1, ch)
	down(false)
	until("the primary", leads)
	c.s.Partition(0, 2, true)
	until("holding its refill gated", func() bool {
		st := c.reps[0].Store()
		ci, ok := st.chunkOf[key]
		return ok && slices.ContainsFunc(st.chunks[ci].pending, func(oi int32) bool {
			return st.ops[oi].req.Recover && st.ops[oi].left == 0 && st.ops[oi].err == nil
		})
	})
	down(true, 1)
	c.s.Heal(0, 2)
	write(9)
	third := c.newest(1, ch)
	down(false)
	until("the primary again", leads)
	c.s.Partition(0, 1, false)
	c.s.Partition(0, 2, false)
	c.s.Crash(0, func(int, int, core.LBA) bool { return true })
	c.s.Restart(0)
	until("serving again", func() bool { return c.s.Node(0).Up() && c.reps[0].Store().Serving() })
	if x, _ := c.reps[0].Store().Index().Chunk(testPool, ch); x.Whole != second || x.Listed != third {
		t.Errorf("after its replay disk 1 has %+v, want the refill's %#x whole and %#x listed", x, second, third)
	}
	down(false, 2)
	down(false, 2, 3)
	c.runFor(4 * RetryAfter)
	if status, data := readBlock(c, ch); status != StatusUnfound {
		t.Errorf("disk 1 alone answers a read %v, bytes %v, want unfound", status, data[:min(1, len(data))])
	}
	c.s.Heal(0, 1)
	c.s.Heal(0, 2)
	down(true, 3)
	down(true)
	c.runFor(10_000_000)
	if status, data := readBlock(c, ch); status != StatusOK || data[0] != 9 {
		t.Errorf("the PG whole again answers a read %v, bytes %v, want the third write", status, data[:min(1, len(data))])
	}
	conformWrite(t, "scripted-replayed-refill", c)
}
