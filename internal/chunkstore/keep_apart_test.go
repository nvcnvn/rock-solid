package chunkstore

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// Disk 1, the primary, died after two writes nobody heard answered: disk 2 holds the first alone, disk 4 both, and disk 3, marked down
// but running, neither. Disk 5, back up, missed even the acknowledged one before them. The first is kept, read, and still read
// once disk 3, then disk 1, is up, and all five disks end with the same blocks. Disk 2's answer to the peering comes last, so disk 3's counts.
func TestTwoUpDisksWithDifferentLaterWritesEndTheSame(t *testing.T) {
	t.Parallel()
	tbl := rtable(1, 2)
	tbl.Pools[0].Replicas = 5
	tbl.Pools[0].PGs[0].Members = append(tbl.Pools[0].PGs[0].Members, Member{Disk: 4}, Member{Disk: 5})
	c := newRCluster(t, tbl)
	ch := chunkIn(pg0, 1, 0)
	moves := func(down ...uint32) {
		c.handUp(func(t *Table) {
			_, e := t.entry(pg0)
			setInterval(t, pg0, e.Interval+1)
			for d := uint32(1); d <= 5; d++ {
				mark(t, pg0, d, MarkUp)
			}
			for _, d := range down {
				mark(t, pg0, d, MarkDown)
			}
		})
	}
	moves(5)
	c.writeWhole(pg0, ch, 0, 3, 0x11)
	acked := c.newest(0, ch)
	first, second := acked+1, acked+2
	c.drop = func(n int, a *core.Action) bool {
		var u Update
		return n == 0 && a.Kind == core.ActNetSend && a.Msg.Len >= headSize && Kind(a.Msg.Body[1]) == KindReplicaWrite &&
			DecodeUpdate(a.Msg.Body[:a.Msg.Len], core.BlockSize, &u) == nil && (a.Peer.Node == 2 || a.Peer.Node == 1 && u.Version == second)
	}
	ids := []core.RequestID{c.write(pg0, ch, 0, bytes.Repeat([]byte{0x22}, core.BlockSize)), c.write(pg0, ch, core.BlockSize, bytes.Repeat([]byte{0x33}, core.BlockSize))}
	c.runFor(1_000_000)
	c.s.Crash(0, func(int, int, core.LBA) bool { return true })
	for d, want := range []uint64{1: first, 2: acked, 3: second, 4: 0} {
		if d > 0 && c.newest(d, ch) != want {
			t.Fatalf("disk %d holds %#x, want %#x", d+1, c.newest(d, ch), want)
		}
	}
	for _, id := range ids {
		if rp, ok := c.cl.replies[id]; ok {
			t.Fatalf("a write disk 3 lacks is answered %+v", rp)
		}
	}

	late := c.s.Time() + 3_000_000
	c.drop = func(n int, a *core.Action) bool { return a.Kind == core.ActNetSend && n == 1 && c.s.Time() < late }
	want := []byte{0x22, 0x11, 0x11}
	reads := func(when string) {
		t.Helper()
		for b, w := range want {
			if got := c.readNow(pg0, ch, uint32(b)*core.BlockSize, core.BlockSize); got[0] != w {
				t.Errorf("%s: block %d reads %#x, want %#x", when, b, got[0], w)
			}
		}
	}
	moves(1, 3)
	reads("disks 1 and 3 down")
	moves(1)
	reads("disk 3 up")
	c.back(0)
	moves()
	reads("all up")
	c.runFor(20_000_000)
	for d := range 5 {
		for b, w := range want {
			if got := c.diskBlock(d, ch, uint16(b)); got[0] != w {
				t.Errorf("disk %d holds %#x in block %d once all are up, want %#x", d+1, got[0], b, w)
			}
		}
	}
}
