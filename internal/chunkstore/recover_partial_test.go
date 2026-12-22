package chunkstore

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// leftOutRun has a chunk missing on two members of PG 0 copied to one of them before the other:
//   - disk 4 is leaving PG 0; it and disk 3 are down while blocks 0 and 1 of the chunk are written, and
//     both come back up;
//   - leaveOut has the primary count disk 4 without room, so it copies the chunk onto disk 3 alone;
//   - with restart, the primary's node crashes and comes back, and the next interval starts;
//   - with write, a client writes blocks 0 and 2, which waits for the copy onto disk 4, room or not;
//   - then letIn has disk 4 count as having room.
//
// Every member then holds the newest bytes of each block, disk 4 no longer lacks the chunk, the write is
// OK, and the primary tracks no covered blocks.
func leftOutRun(t *testing.T, restart, write bool, leaveOut, letIn func(r *Replica)) {
	c, ch := leftOut(t, leaveOut)
	if restart {
		c.s.CrashRandom(0)
		for i := 0; !c.s.Node(0).Up() || c.reps[0].Store().phase != serving; i++ {
			if i > 1_000_000 || !c.step() {
				t.Fatal("the primary never served again")
			}
		}
		c.call(0, func(_ *core.Context, r *Replica, _ *ReplicaOutput) { leaveOut(r) })
		c.publish(c.next(func(t *Table) { _, e := t.entry(pg0); setInterval(t, pg0, e.Interval+1) }), true)
	}
	want := []byte{1, 2, 0}
	var ids []core.RequestID
	if write {
		want = []byte{3, 2, 4}
		for _, b := range []uint32{0, 2} {
			ids = append(ids, c.write(pg0, ch, b*core.BlockSize, bytes.Repeat(want[b:b+1], core.BlockSize)))
		}
		c.settle()
	}
	c.call(0, func(_ *core.Context, r *Replica, _ *ReplicaOutput) { letIn(r) })
	c.runFor(3 * RetryAfter)
	for _, id := range ids {
		if rp := c.reply(id); rp.Status != StatusOK {
			t.Fatalf("a write waiting on the copy onto disk 4 answered %+v", rp)
		}
	}
	if x := c.listed(3, ch); x.ListedIn != 0 {
		t.Fatalf("disk 4 still lacks the chunk, listed in interval %d", x.ListedIn)
	}
	for d := range c.reps {
		for b, v := range want {
			c.blockIs(d, ch, uint16(b), v)
		}
	}
	if n := len(c.reps[0].Store().covers); n != 0 {
		t.Fatalf("the primary tracks the covered blocks of %d chunks with none missing", n)
	}
}

// A chunk two members lack, copied to one while a leaving member has no room for it, is copied to the
// leaving member once a client write waits on it, or it has room, in the same interval or after the
// primary restarted.
func TestAChunkCopiedToAMemberIsCopiedToALeavingOneLater(t *testing.T) {
	t.Parallel()
	for _, restart := range []bool{false, true} {
		for _, write := range []bool{false, true} {
			t.Run(fmt.Sprintf("restart %v, write %v", restart, write), func(t *testing.T) {
				t.Parallel()
				leftOutRun(t, restart, write, noRoomOn4, roomOn4)
			})
		}
	}
}

// leftOut is leftOutRun's cluster and chunk once the copy onto disk 3 landed.
func leftOut(t *testing.T, leaveOut func(r *Replica)) (*rcluster, core.ChunkID) {
	tbl := rtable(1, 2)
	tbl.Pools[0].PGs[0].Members = append(tbl.Pools[0].PGs[0].Members, Member{Disk: 4, Leaving: true})
	c := newRCluster(t, tbl)
	ch := chunkIn(pg0, 1, 0)
	marks := func(m Mark) Table {
		return c.next(func(t *Table) {
			_, e := t.entry(pg0)
			setInterval(t, pg0, e.Interval+1)
			e.Members[2].Mark, e.Members[3].Mark = m, m
		})
	}
	c.publish(marks(MarkDown), true)
	c.writeWhole(pg0, ch, 0, 1, 1)
	c.writeWhole(pg0, ch, 1, 1, 2)
	c.call(0, func(_ *core.Context, r *Replica, _ *ReplicaOutput) { leaveOut(r) })
	c.publish(marks(MarkUp), true)
	c.settle()
	if on3, on4 := c.listed(2, ch).ListedIn, c.listed(3, ch).ListedIn; on3 != 0 || on4 == 0 {
		t.Fatalf("the chunk is listed on disk 3 in interval %d and on disk 4 in %d, want on disk 4 alone", on3, on4)
	}
	return c, ch
}

func noRoomOn4(r *Replica) { r.SetDisk(4, core.BlocksPerChunk-24, 0) }

func roomOn4(r *Replica) { r.SetDisk(4, 1000*core.BlocksPerChunk, 0) }

// While a leaving member still lacks a chunk another got, its primary tracks what the interval covers
// in it, and stops once the member goes, the primary leads the PG no more, or the chunk is deleted.
func TestTheCoverOfAChunkALeavingMemberLacksEnds(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(c *rcluster, ch core.ChunkID){
		"the member goes": func(c *rcluster, _ core.ChunkID) {
			c.publish(c.next(func(t *Table) {
				_, e := t.entry(pg0)
				setInterval(t, pg0, e.Interval+1)
				e.Members = e.Members[:3]
			}), true)
		},
		"the member's disk is lost": func(c *rcluster, _ core.ChunkID) {
			c.publish(c.next(func(t *Table) { mark(t, pg0, 4, MarkDown) }), true)
		},
		"another disk leads": func(c *rcluster, _ core.ChunkID) {
			c.publish(c.next(func(t *Table) { mark(t, pg0, 1, MarkDown) }), true)
		},
		"the copy fails and another disk leads": func(c *rcluster, _ core.ChunkID) {
			ahead := cloneTable(c.table)
			setInterval(&ahead, pg0, c.pgFields(pg0).Interval+1)
			ahead.Epoch++
			c.call(3, func(_ *core.Context, r *Replica, _ *ReplicaOutput) { r.table = ahead })
			asks := len(c.asks)
			c.call(0, func(_ *core.Context, r *Replica, _ *ReplicaOutput) { roomOn4(r) })
			c.runFor(3 * RetryAfter)
			if len(c.asks) == asks {
				c.t.Fatal("disk 4 refused no copy")
			}
			c.publish(c.next(func(t *Table) { mark(t, pg0, 1, MarkDown); t.Epoch++ }), true)
		},
		"the chunk is deleted": func(c *rcluster, ch core.ChunkID) {
			id := c.update(c.pgFields(pg0), ch, 0, nil, core.ChunkSize, nil)
			c.runFor(3 * RetryAfter)
			if rp := c.reply(id); rp.Status != StatusOK {
				c.t.Fatalf("the punch of the whole chunk answered %+v", rp)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, ch := leftOut(t, noRoomOn4)
			covers := func() int { return len(c.reps[0].Store().covers) }
			if covers() != 1 {
				t.Fatalf("the primary tracks %d chunks while disk 4 lacks one", covers())
			}
			end(c, ch)
			c.settle()
			if covers() != 0 {
				t.Fatalf("the primary still tracks %d chunks", covers())
			}
		})
	}
}

// Two recovery writes of a chunk in one interval, each to another member, with writes of the interval
// ordered before, between and after them: each leaves out every block a write ordered before it
// covers, the second those of all before it, and carries the rest, at the newest version ordered before
// it. The second lands on this disk, which then reads the newest bytes of each block.
func TestASecondRecoveryWriteOfAnIntervalLeavesOutAllItCovered(t *testing.T) {
	h := newRecoveryHarness(t)
	const k = 7
	h.s.Cover(testPool, chunkC, k)
	write := func(b uint32, v byte) uint64 {
		id := h.id()
		h.s.Write(&h.ctx, Request{Pool: testPool, ID: id, Chunk: chunkC, Off: b * core.BlockSize, Len: core.BlockSize, Buf: h.writeBuf(b*core.BlockSize, fill(core.BlockSize, v)), Interval: k, Gated: true}, &h.out)
		h.take()
		return id
	}
	img := map[uint16]byte{0: 1, 1: 1, 2: 1, 3: 1, 4: 1}
	recover := func(relay bool, after uint64, want ...uint16) uint64 {
		t.Helper()
		id := h.recoverWrite(Request{Pool: testPool, Chunk: chunkC, Interval: k, Gated: true, Relay: relay, Ver: MakeVersion(3, 1), Buf: recoveryBuf(h, img)})
		h.settle()
		_, got := mapOf(t, h.ordered[id])
		for _, b := range want {
			if got[b] != 1 {
				t.Fatalf("the copy carries %v, want blocks %v of the image", got, want)
			}
		}
		if v, w := h.durableAt[id].Version, h.durableAt[after].Version; len(got) != len(want) || v != w {
			t.Fatalf("the copy carries %v at %#x, want blocks %v at %#x", got, v, want, w)
		}
		return id
	}
	w0, w1 := write(4, 5), write(0, 5)
	first := recover(true, w1, 1, 2, 3)
	w2, w3 := write(0, 6), write(1, 7)
	second := recover(false, w3, 2, 3)
	w4 := write(2, 8)
	h.settle()
	for _, id := range []uint64{w0, w1, first, w2, w3, second, w4} {
		h.s.Commit(&h.ctx, testPool, chunkC, id, &h.out)
		h.take()
		h.settle()
	}
	for b, want := range []byte{6, 7, 8, 1, 5} {
		if got := h.readNow(chunkC, uint32(b)*core.BlockSize, core.BlockSize); !bytes.Equal(got, fill(core.BlockSize, want)) {
			t.Fatalf("block %d reads %#x, want %#x", b, got[0], want)
		}
	}
}
