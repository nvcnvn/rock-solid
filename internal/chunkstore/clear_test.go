package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A write nobody acknowledged is on disk 3 alone when it goes away. The PG, active without it, answers
// a read of the chunk as absent, on which a client may add it to a file as a chunk that holds nothing.
// Disk 3's return brings the write back to no read.
func TestAChunkReadAbsentStaysAbsentWhenAnAwayDiskReturns(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.replicaWrite(2, ch, MakeVersion(1, 1))
	c.settle()
	if v := c.newest(2, ch); v != MakeVersion(1, 1) || c.newest(0, ch) != 0 || c.newest(1, ch) != 0 {
		t.Fatalf("disk 3 holds the chunk at %#x, disks 1 and 2 at %#x and %#x", v, c.newest(0, ch), c.newest(1, ch))
	}
	absent := func(when string) {
		t.Helper()
		id := c.read(pg0, ch, 0, core.BlockSize, c.primary(pg0))
		c.until(id)
		if rp := c.reply(id); rp.Status != StatusOK || rp.Version != 0 {
			t.Fatalf("%s a read answers %v at version %#x", when, rp.Status, rp.Version)
		}
	}
	c.publish(c.next(func(t *Table) { mark(t, pg0, 3, MarkDown) }), true)
	absent("without disk 3")
	c.publish(c.next(func(t *Table) { mark(t, pg0, 3, MarkUp) }), true)
	c.runFor(3 * RetryAfter)
	c.settle()
	absent("with disk 3 back")
	c.publish(c.next(func(t *Table) { mark(t, pg0, 1, MarkDown) }), true)
	absent("with disk 1 gone")
}

// A punch for one version of a chunk is ordered while the chunk is at it, and once: sent again as
// another request, or after a write, by a primary that changed too, it answers StatusMismatch and
// changes nothing.
func TestAPunchForAVersionSparesALaterOne(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 0, 1, 7)
	at := MakeVersion(1, 1)
	punch := func(want Status) {
		t.Helper()
		id := c.update(c.pgFields(pg0), ch, 0, nil, core.ChunkSize, func(u *Update) { u.HasExpect, u.Expect = true, at })
		c.until(id)
		if rp := c.reply(id); rp.Status != want {
			t.Fatalf("the punch answers %v, want %v", rp.Status, want)
		}
	}
	punch(StatusOK)
	punch(StatusMismatch)
	c.writeWhole(pg0, ch, 0, 1, 5)
	punch(StatusMismatch)
	old := c.primary(pg0)
	c.publish(c.next(func(t *Table) { mark(t, pg0, uint32(old+1), MarkDown) }), true)
	if c.primary(pg0) == old {
		t.Fatal("the primary did not change")
	}
	punch(StatusMismatch)
	if got := c.readNow(pg0, ch, 0, core.BlockSize); got[0] != 5 {
		t.Fatalf("the later write reads %#x", got[0])
	}
}
