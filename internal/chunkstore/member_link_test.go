package chunkstore

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// A primary has 16 MiB of clients' writes on their way to one member, and copies four chunks of 4 MiB there
// that clients write to, when the link between the two breaks once: more than a link holds. The member asks for the images of four chunks
// more meanwhile, which it leads and lacks itself. Every node is well from then on, so every write is answered, and no link closes for what
// is on it. The last write may find the primary's pool full, which refuses it or breaks the client's link: the client sends that one again.
func TestAPrimarysCopiesAllReachAMemberAfterTheirLinkBreaks(t *testing.T) {
	seeds.Find(t, 5, 8, "a pool with room for all but the last write", func(seed uint64) bool { return copiesPastABrokenLink(t, seed) })
}

// copiesPastABrokenLink reports false if the pool had no room for a write before the last, as recovery's copies fill it on 1 schedule in 20.
func copiesPastABrokenLink(t *testing.T, seed uint64) bool {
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
	c := newRClusterOn(t, tbl, sim.New(seed, set))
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
	broke := false
	c.cl.lost = func(peer core.NodeID) { broke = broke || peer == c.at(0) }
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
	last := ids[len(ids)-1]
	again := func() { c.resend(last, pg1, chunkIn(pg1, 4, (writes-1)/4), (writes-1)%4*long, data) }
	for range 20 {
		if _, ok := c.cl.replies[last]; broke && !ok {
			again()
		}
		broke = false
		c.runFor(sec / 10)
		if rp, ok := c.cl.replies[last]; ok && rp.Status == StatusRefused {
			again()
		}
	}
	if slices.ContainsFunc(ids[:len(ids)-1], func(id core.RequestID) bool { return c.cl.replies[id].Status == StatusRefused }) {
		return false
	}
	open := 0
	for _, id := range ids {
		if rp, ok := c.cl.replies[id]; !ok || rp.Status != StatusOK {
			open++
		}
	}
	if open > 0 || c.s.LinksFull() > 0 {
		t.Errorf("4 s after the link broke, %d of %d writes have no answer; %d links closed for a full queue", open, len(ids), c.s.LinksFull())
	}
	return true
}

// A member parks the copies of a session its session table does not know, more of them than the link to it has room for, and answers
// none, but grants its primary leases as before. The parked copies have left the link, so a write of a session it knows goes on.
func TestCopiesAMemberParksHoldNoRoomOfOthersOnTheirLink(t *testing.T) {
	tbl := rtable(2, 1)
	for i := range tbl.Pools[0].PGs {
		tbl.Pools[0].PGs[i].Members = []Member{{Disk: 1}, {Disk: 2}}
	}
	set := sim.DefaultSettings()
	set.PoolBytes = storageLoopPool
	c := newRClusterOn(t, tbl, sim.New(1, set))
	c.setSessions(SessionTable{Version: 9, Next: 3, Live: []uint64{1, 2}}, 0)
	data := bytes.Repeat([]byte{7}, 1<<20)
	var parked []core.RequestID
	for i := range uint32(LinkRoom>>20 + 2) {
		parked = append(parked, c.update(c.pgFields(pg0), chunkIn(pg0, 2, i/4), i%4<<20, data, 0, func(u *Update) { u.Session = 2 }))
	}
	c.runFor(10_000)
	well := core.PGID{Pool: testPool, Index: 1}
	id, from := c.write(well, chunkIn(well, 2, 0), 0, data[:core.BlockSize]), c.s.Time()
	for c.s.Time() < from+5*sec {
		if _, ok := c.cl.replies[id]; ok {
			break
		}
		c.runFor(1_000)
	}
	if rp, ok := c.cl.replies[id]; !ok || rp.Status != StatusOK {
		t.Errorf("the write beside the parked copies: %+v, answered %v, after %d ms", rp, ok, (c.s.Time()-from)/1000)
	}
	for _, p := range parked {
		if rp, ok := c.cl.replies[p]; ok {
			t.Fatalf("the case shows nothing: write %d of the session the member does not know was answered %+v", p, rp)
		}
	}
}

// A primary lacks four chunks that client writes wait on, and one member alone holds them. That member's four images together pass what a
// link holds, here with the link scaled down, and are sent faster than the link carries them. The primary gets them all the same.
func TestImagesThatTogetherPassALinksQueueAllArrive(t *testing.T) {
	tbl := rtable(4, 1)
	_, e := tbl.entry(pg0)
	e.Members = []Member{{Disk: 1}, {Disk: 2, Mark: MarkDown}}
	set := sim.DefaultSettings()
	set.PoolBytes, set.PoolReserve = storageLoopPool, RecoveryReserve(testConfig())
	set.LinkQueue = (maxRecoveries - 2) * core.ChunkSize
	c := newRClusterOn(t, tbl, sim.New(1, set))
	var chs []core.ChunkID
	for i := range uint32(maxRecoveries) {
		chs = append(chs, chunkIn(pg0, 4, i))
		c.writeWhole(pg0, chs[i], 0, core.BlocksPerChunk, byte(i+1))
	}
	c.s.Queue(0, 1, 200_000)
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 2)
		_, e := t.entry(pg0)
		e.Members = []Member{{Disk: 2}, {Disk: 1}}
	}), true)
	var ws []core.RequestID
	for _, ch := range chs {
		ws = append(ws, c.write(pg0, ch, 0, bytes.Repeat([]byte{0x77}, core.BlockSize)))
	}
	c.runFor(5 * sec)
	open := 0
	for _, w := range ws {
		if rp, ok := c.cl.replies[w]; !ok || rp.Status != StatusOK {
			open++
		}
	}
	t.Logf("%d links closed for a full queue", c.s.LinksFull())
	if open > 0 {
		t.Errorf("%d of %d writes have no answer after 5 s", open, len(ws))
	}
	if c.s.LinksFull() == 0 {
		t.Error("the case shows nothing: no link closed for a full queue")
	}
}
