package chunkstore

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A primary has 16 MiB of clients' writes on their way to one member, and copies four chunks of 4 MiB there
// that clients write to, when the link between the two breaks once: more than a link holds. The member asks for the images of four chunks
// more meanwhile, which it leads and lacks itself. Every node is well from then on, so every write is answered, and no link closes for what
// is on it.
func TestAPrimarysCopiesAllReachAMemberAfterTheirLinkBreaks(t *testing.T) {
	const chunks, writes, long = 4, 16, 1 << 20
	tbl := rtable(4, 1)
	for i := range tbl.Pools[0].PGs {
		tbl.Pools[0].PGs[i].Members = []Member{{Disk: 1}, {Disk: 2}}
	}
	pg1, back := core.PGID{Pool: testPool, Index: 1}, core.PGID{Pool: testPool, Index: 2}
	tbl.Pools[0].PGs[back.Index].Members = []Member{{Disk: 2}, {Disk: 1}}
	set := sim.DefaultSettings()
	set.PoolBytes, set.PoolOn = storageLoopPool, map[uint32]int{2: 256 << 20}
	set.PoolReserve = RecoveryReserve(testConfig())
	set.Use = MsgUse
	set.KeepFree[0], set.KeepFree[1] = PoolKeeps(storageLoopPool)
	c := newRClusterOn(t, tbl, sim.New(1, set))
	data := bytes.Repeat([]byte{7}, long)
	c.publish(c.next(func(t *Table) { mark(t, pg0, 2, MarkDown); mark(t, back, 2, MarkDown) }), true)
	for i := range uint32(chunks) {
		for off := uint32(0); off < core.ChunkSize; off += long {
			c.until(c.write(pg0, chunkIn(pg0, 4, i), off, data))
			c.until(c.write(back, chunkIn(back, 4, i), off, data))
		}
	}
	for n := range 2 {
		c.call(n, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.grantsAsOf = 0 }) // no copy no write waits for
	}
	c.publish(c.next(func(t *Table) { mark(t, pg0, 2, MarkUp); mark(t, back, 2, MarkUp) }), true)
	c.settle()
	c.s.Queue(0, 1, 100_000)
	var ids []core.RequestID
	for i := range uint32(chunks) {
		ids = append(ids, c.write(pg0, chunkIn(pg0, 4, i), 0, data[:core.BlockSize]), c.write(back, chunkIn(back, 4, i), 0, data[:core.BlockSize]))
	}
	c.runFor(20_000)
	for i := range uint32(writes) {
		ids = append(ids, c.write(pg1, chunkIn(pg1, 4, i/4), i%4*long, data))
	}
	c.runFor(20_000)
	c.s.Partition(0, 1, false)
	c.write(pg1, chunkIn(pg1, 4, 9), 0, data[:core.BlockSize])
	c.runFor(1_000)
	c.s.Heal(0, 1)
	c.s.Queue(0, 1, 0)
	c.runFor(2 * sec)
	open := 0
	for _, id := range ids {
		if rp, ok := c.cl.replies[id]; !ok || rp.Status != StatusOK {
			open++
		}
	}
	if open > 0 || c.s.LinksFull() > 0 {
		t.Errorf("2 s after the link broke, %d of %d writes have no answer; %d links closed for a full queue", open, len(ids), c.s.LinksFull())
	}
}
