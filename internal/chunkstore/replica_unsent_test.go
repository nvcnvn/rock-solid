package chunkstore

import (
	"bytes"
	"errors"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// refusedForRoom sends a write of a block to chunk ch of pg, led by disk 1, whose pool has one block left when it comes: it is taken in, and there
// is no buffer to send its members. It reports false if the write is not refused so, as when the interval ended before it came.
func (c *rcluster) refusedForRoom(pg core.PGID, ch core.ChunkID, data []byte) (core.RequestID, bool) {
	c.t.Helper()
	pool := c.s.Node(0).Pool()
	var full []core.IOBuf
	for pool.Available() > core.BlockSize {
		b, err := pool.Alloc(core.BlockSize)
		if err != nil {
			c.t.Fatal(err)
		}
		full = append(full, b)
	}
	refused := pool.Use().Refused
	w := c.write(pg, ch, 0, data)
	for n := 0; pool.Use().Refused == refused; n++ {
		if n == 300 || !c.step() {
			return w, false
		}
	}
	for _, b := range full {
		pool.Free(b)
	}
	return w, true
}

// A write W1 waits for disk 3, a slow member. The primary's pool has no buffer to send W2, to the same chunk, to its
// members. Then disk 3 fails W1, which ends the interval. The primary asks for the next one, and in it the
// chunk takes writes again: W2, which no member was sent, must not be waited for.
func TestAWriteWithNoBufferForItsMembersDoesNotHoldUpTheNextInterval(t *testing.T) {
	t.Parallel()
	seeds.Find(t, 1, 40, "W2 at the primary while W1 waits for disk 3", func(seed uint64) bool { return writeWithNoBuffer(t, seed) })
}

func writeWithNoBuffer(t *testing.T, seed uint64) bool {
	c := newRClusterOn(t, rtable(1, 2), sim.New(seed, sim.DefaultSettings()))
	c.settle()
	ch, block := chunkIn(pg0, 1, 0), func(b byte) []byte { return bytes.Repeat([]byte{b}, core.BlockSize) }
	bad := c.s.Node(2).Disk(0)
	bad.SetSlow(100)
	bad.Inject(sim.Fault{Effect: sim.FailIO, When: sim.Once(sim.OnKind(core.ActDiskWrite))})
	w1 := c.write(pg0, ch, 0, block(1))
	c.runFor(2_000)
	if _, ok := c.cl.replies[w1]; ok {
		t.Fatal("W1 does not wait for disk 3")
	}
	w2, ok := c.refusedForRoom(pg0, ch, block(2))
	if !ok {
		return false
	}
	c.runFor(5 * sec)
	if rp := c.cl.replies[w2]; rp.Status != StatusRefused {
		t.Errorf("W2 is answered %+v, not told to come again", rp)
	}
	if len(c.asks) == 0 {
		t.Fatal("the primary asks for no interval 5 s after disk 3 failed W1")
	}
	c.publish(c.next(func(t *Table) { mark(t, pg0, 3, MarkDown) }), true)
	w3 := c.write(pg0, ch, 0, block(3))
	c.runFor(sec)
	if rp, ok := c.cl.replies[w3]; !ok || rp.Status != StatusOK {
		t.Errorf("a write in the next interval is answered %v %+v", ok, rp)
	}
	return true
}

// W1 waits for disk 3, whose acknowledgments do not come. W2 finds no buffer for its members and is refused. W3 takes W2's number, and disks 1 and 2
// log it. The primary holds that version whole, as disk 2 does, and says so to peering: W2 was no version of the chunk.
func TestAWriteThatTakesARefusedOnesNumberIsWholeAtItsPrimary(t *testing.T) {
	t.Parallel()
	c := newRClusterOn(t, rtable(1, 2), sim.New(1, sim.DefaultSettings()))
	c.settle()
	ch, block := chunkIn(pg0, 1, 0), func(b byte) []byte { return bytes.Repeat([]byte{b}, core.BlockSize) }
	c.intake = func(ctx *core.Context, d int, ev *core.Event) bool {
		if d != 0 || ev.Kind != core.EvNetRecv || ev.Peer != c.loops[2] {
			return false
		}
		frame, _ := Frame(ctx.Pool, &ev.Msg)
		return Kind(frame[1]) == KindAck
	}
	w1 := c.write(pg0, ch, 0, block(1))
	c.runFor(2_000)
	w2, ok := c.refusedForRoom(pg0, ch, block(2))
	if !ok {
		t.Fatal("W2 is not refused for room")
	}
	c.write(pg0, ch, 0, block(3))
	c.runFor(5_000)
	if _, ok := c.cl.replies[w1]; ok || c.cl.replies[w2].Status != StatusRefused {
		t.Fatalf("W1 is answered %v; W2 %+v", ok, c.cl.replies[w2])
	}
	for d := range 2 {
		if v := c.reps[d].st.Whole(pg0.Pool, ch); v != MakeVersion(1, 2) {
			t.Errorf("disk %d reports %#x whole, not W3 as 1.2", d+1, v)
		}
	}
}

// Snapshot 1 is taken while a write waits for the members. The first write after it finds no buffer for its members; the next one overwrites the block. The snapshot reads
// what the block held before.
func TestARefusedWriteLeavesTheSnapshotsBlocksToTheNext(t *testing.T) {
	h := newHarness(t, testConfig())
	block := func(v byte) []byte { return fill(core.BlockSize, v) }
	h.gatedAt(chunkC, 0, block(1), 1, 0)
	h.settle()
	h.pool.KeepFree(h.pool.Size(), 0)
	refused := h.gatedAt(chunkC, 0, block(2), 1, 1)
	h.pool.KeepFree(0, 0)
	if err := h.reply(refused).Err; !errors.Is(err, core.ErrPoolExhausted) {
		t.Fatalf("the write with no buffer for its members is answered %v", err)
	}
	h.gatedAt(chunkC, 0, block(3), 1, 1)
	h.settle()
	h.commit(chunkC, MakeVersion(1, 1))
	h.commit(chunkC, MakeVersion(1, 2))
	h.settle()
	if now, then := h.block(chunkC, 0, 0)[0], h.block(chunkC, 0, 1)[0]; now != 3 || then != 1 {
		t.Errorf("the block reads %d, and %d in the snapshot; want 3 and 1", now, then)
	}
}
