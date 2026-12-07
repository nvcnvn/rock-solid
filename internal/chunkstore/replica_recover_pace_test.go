package chunkstore

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A client write to a slow member waits behind at most one chunk of a recovery copying eight onto
// it, not behind maxRecoveries of them: a member's log takes writes in the order they come, and
// on a slow disk each chunk ahead adds a whole chunk's flushes (#107).
func TestAClientWriteWaitsBehindOneCopyOnASlowMember(t *testing.T) {
	t.Parallel()
	const chunks, slow, most = 8, 20, 256
	set := sim.DefaultSettings()
	set.PoolBytes = 64 << 20
	c := newRClusterOn(t, rtable(4, 2), sim.New(1, set))
	c.publish(c.next(func(t *Table) { mark(t, pg0, 3, MarkDown) }), true)
	for i := range uint32(chunks) {
		for b := uint16(0); b < core.BlocksPerChunk; b += most {
			c.writeWhole(pg0, chunkIn(pg0, 4, i), b, most, byte(1+i))
		}
	}
	c.reps[0].plant.noRecovery = true
	c.publish(c.next(func(t *Table) { mark(t, pg0, 3, MarkUp) }), true)
	c.settle()
	c.s.Node(2).Disk(0).SetSlow(slow)
	timed := func(ch core.ChunkID, blocks int) core.Tick {
		start := c.s.Time()
		w := c.write(pg0, ch, 0, bytes.Repeat([]byte{9}, blocks*core.BlockSize))
		c.until(w)
		if rp := c.reply(w); rp.Status != StatusOK {
			t.Fatalf("write answered %+v", rp)
		}
		return c.s.Time() - start
	}
	idle := timed(chunkIn(pg0, 4, chunks), 1)
	mib := timed(chunkIn(pg0, 4, chunks+1), most)
	c.settle()
	sends := c.watchRecoveries()
	c.reps[0].plant.noRecovery = false
	c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.recoverWork(ctx, out) })
	for range 100_000 {
		if len(*sends) > 0 || !c.step() {
			break
		}
	}
	if len(*sends) == 0 {
		t.Fatalf("no recovery write sent by %d", c.s.Time())
	}
	behind := timed(chunkIn(pg0, 4, chunks+2), 1)
	chunk := mib * core.BlocksPerChunk / most
	t.Logf("a block's write: %d us idle, %d behind recovery; a chunk's: %d", idle, behind, chunk)
	if behind > idle+chunk {
		t.Fatalf("a block's write took %d us behind recovery, past %d idle and %d a chunk", behind, idle, chunk)
	}
	c.settle()
	for i := range uint32(chunks) {
		if x := c.listed(2, chunkIn(pg0, 4, i)); x.ListedIn != 0 {
			t.Fatalf("disk 3 still lists chunk %d: %+v", i, x)
		}
	}
}
