package chunkstore

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// Two of three disks are out in turn, and no acknowledged write is lost (#514): disk 3 misses the acknowledged write; the next
// write, or punch, reaches disk 2 while disk 1, the primary, restarts before its own log holds it, or once that log
// failed it. Disk 1 runs but
// stays marked down, as flap damping or a failed disk's minute has it, and disk 3 is back,
// whose answer to the peering comes last. The chunk is served from disk 2, and
// what a client read stays once disk 1, which answers without it, is up and disk 2 down.
func TestAChunkIsServedWhileADownDiskLacksItsNewestWrite(t *testing.T) {
	t.Parallel()
	for _, o := range []struct {
		name         string
		punch, fails bool
	}{{name: "a write"}, {name: "a punch", punch: true}, {name: "a write disk 1's log fails", fails: true}, {name: "a punch disk 1's log fails", punch: true, fails: true}} {
		t.Run(o.name, func(t *testing.T) {
			t.Parallel()
			c := clusterOf(t, 3, 2)
			ch := chunkIn(pg0, 1, 0)
			c.handUp(func(t *Table) { setInterval(t, pg0, 2); mark(t, pg0, 3, MarkDown) })
			c.writeWhole(pg0, ch, 0, 2, 0x11)
			acked := c.newest(1, ch)

			if o.fails {
				c.s.Node(0).Disk(0).Inject(sim.Fault{Effect: sim.FailIO, When: sim.Once(sim.OnKind(core.ActDiskWrite))})
			} else {
				c.s.Node(0).Disk(0).SetSlow(1000)
			}
			want := bytes.Repeat([]byte{0x22}, core.BlockSize)
			var last core.RequestID
			if o.punch {
				want = make([]byte, core.BlockSize)
				last = c.update(c.pgFields(pg0), ch, 0, nil, core.BlockSize, nil)
			} else {
				last = c.write(pg0, ch, 0, want)
			}
			for c.newest(1, ch) == acked {
				if !c.step() {
					t.Fatal("disk 2 never logged the second write")
				}
			}
			if o.fails {
				c.runFor(1_000_000)
			}
			c.s.Crash(0, func(int, int, core.LBA) bool { return false })
			c.s.Node(0).Disk(0).SetSlow(1)
			c.s.Restart(0)
			c.runFor(1_000_000)
			if v := c.newest(0, ch); v != acked {
				t.Fatalf("disk 1 holds %#x once it lost the second write, want the acknowledged %#x alone", v, acked)
			}
			if rp, ok := c.cl.replies[last]; ok && rp.Status == StatusOK {
				t.Fatalf("the second write is answered %+v though disk 1 lost it", rp)
			}

			late := c.s.Time() + 3_000_000
			c.drop = func(d int, a *core.Action) bool { return a.Kind == core.ActNetSend && d == 2 && c.s.Time() < late }
			c.handUp(func(t *Table) {
				_, e := t.entry(pg0)
				setInterval(t, pg0, e.Interval+1)
				mark(t, pg0, 1, MarkDown)
				mark(t, pg0, 3, MarkUp)
			})
			reads := func(when string) {
				t.Helper()
				if got := c.readNow(pg0, ch, 0, core.BlockSize); !bytes.Equal(got, want) {
					t.Fatalf("%s: block 0 reads %#x, want %#x", when, got[0], want[0])
				}
				if got := c.readNow(pg0, ch, core.BlockSize, core.BlockSize); got[0] != 0x11 {
					t.Fatalf("%s: block 1 reads %#x, want the acknowledged 0x11", when, got[0])
				}
			}
			reads("disk 1 down")
			c.handUp(func(t *Table) {
				_, e := t.entry(pg0)
				setInterval(t, pg0, e.Interval+1)
				mark(t, pg0, 1, MarkUp)
				mark(t, pg0, 2, MarkDown)
			})
			reads("disk 1 up, and disk 2, which held the write, down")
			c.writeWhole(pg0, ch, 0, 1, 0x33)
			want = bytes.Repeat([]byte{0x33}, core.BlockSize)
			c.handUp(func(t *Table) {
				_, e := t.entry(pg0)
				setInterval(t, pg0, e.Interval+1)
				mark(t, pg0, 2, MarkUp)
			})
			reads("all up")
			for d := range 3 {
				if got := c.diskBlock(d, ch, 0); !bytes.Equal(got, want) {
					t.Errorf("disk %d holds %#x once all are up, want %#x", d+1, got[0], want[0])
				}
			}
		})
	}
}

// The same, the second write being of a session that is fenced before the group peers again: it may be kept, ordered before every
// write of its lock's next holder, whose read at its floor then returns it and goes on returning it once disk 1 is up.
func TestAFencedWriteKeptOverADownDisksVersionStaysUnderTheNextHolder(t *testing.T) {
	t.Parallel()
	c := clusterOf(t, 3, 2)
	ch := chunkIn(pg0, 1, 0)
	c.handUp(func(t *Table) { setInterval(t, pg0, 2); mark(t, pg0, 3, MarkDown) })
	c.writeWhole(pg0, ch, 0, 1, 0x11)
	acked := c.newest(1, ch)
	c.s.Node(0).Disk(0).SetSlow(1000)
	c.update(c.pgFields(pg0), ch, 0, bytes.Repeat([]byte{0x22}, core.BlockSize), 0, func(u *Update) { u.Session = 1 })
	for c.newest(1, ch) == acked {
		if !c.step() {
			t.Fatal("disk 2 never logged the second write")
		}
	}
	c.s.Crash(0, func(int, int, core.LBA) bool { return false })
	c.s.Node(0).Disk(0).SetSlow(1)
	c.s.Restart(0)
	c.runFor(1_000_000)
	c.setSessions(SessionTable{Version: 9, Acked: 9, Next: 3, Live: []uint64{2}}, 0, 1, 2)
	late := c.s.Time() + 3_000_000
	c.drop = func(d int, a *core.Action) bool { return a.Kind == core.ActNetSend && d == 2 && c.s.Time() < late }
	c.handUp(func(t *Table) {
		_, e := t.entry(pg0)
		setInterval(t, pg0, e.Interval+1)
		mark(t, pg0, 1, MarkDown)
		mark(t, pg0, 3, MarkUp)
	})
	first, b := c.floorRead(ch, 9, c.primary(pg0))
	if first.Status != StatusOK {
		t.Fatalf("the next holder's read is answered %+v", first)
	}
	c.handUp(func(t *Table) {
		_, e := t.entry(pg0)
		setInterval(t, pg0, e.Interval+1)
		mark(t, pg0, 1, MarkUp)
	})
	if again, b2 := c.floorRead(ch, 9, c.primary(pg0)); again.Status != StatusOK || b2 != b {
		t.Fatalf("the next holder read %#x, then %#x (%+v), and wrote nothing", b, b2, again)
	}
}
