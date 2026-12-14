package chunkstore

import (
	"bytes"
	"errors"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// The writes a recovery holds back cannot starve it of its buffer. Disks 1 and 3 lack chunk X when
// primary disk 2 orders write W to its block 0; then every block of disk 2's pool outside the
// reserve is taken, as a mount on its node takes them for flushes that wait on such writes
// (write-back run seed 17906330, where the read failed every second for ever). Disk 2 still reads
// X, leaves out the block W covers and copies the rest to both.
func TestARecoveryFindsItsBufferInAPoolTheWritesItHoldsFill(t *testing.T) {
	t.Parallel()
	tbl := rtable(4, 1)
	_, e := tbl.entry(pg0)
	e.Members = []Member{{Disk: 2}, {Disk: 1, Mark: MarkDown}, {Disk: 3, Mark: MarkDown}}
	set := sim.DefaultSettings()
	set.PoolReserve = RecoveryReserve(testConfig())
	c := newRClusterOn(t, tbl, sim.New(1, set))
	plantAll(c, func(p *replicaPlants) { p.writeOnLister = true })
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 0, 2, 1)
	c.reps[1].plant.noRecovery = true
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 2)
		_, e := t.entry(pg0)
		e.Members = []Member{{Disk: 2}, {Disk: 1}, {Disk: 3}}
	}), true)
	w := c.write(pg0, ch, 0, bytes.Repeat([]byte{8}, core.BlockSize))
	c.until(w)
	for pool := c.s.Node(1).Pool(); ; {
		if _, err := pool.Alloc(core.BlockSize); err != nil {
			break
		}
	}
	c.reps[1].plant.noRecovery = false
	c.runFor(RetryAfter / 2)
	c.settle()
	for _, d := range []int{0, 2} {
		c.blockIs(d, ch, 0, 8)
		c.blockIs(d, ch, 1, 1)
		if x := c.listed(d, ch); x.ListedIn != 0 {
			t.Fatalf("disk %d holds %+v", d+1, x)
		}
	}
}

// A chunk written a block at a time in an older interval carries a resend entry per write, 1,024
// records of 48 bytes, so its recovery image's head is 13 blocks: with the pool full outside the
// reserve, as above, the image and its 1,024 one-block fetches with their headers still find their
// buffers, where a reserve counting a 4-block head failed the read every second as in #194.
func TestARecoveryOfAChunkOfOneBlockWritesFindsItsBuffers(t *testing.T) {
	t.Parallel()
	tbl := rtable(4, 1)
	_, e := tbl.entry(pg0)
	e.Members = []Member{{Disk: 2}, {Disk: 1, Mark: MarkDown}, {Disk: 3, Mark: MarkDown}}
	set := sim.DefaultSettings()
	set.PoolBytes, set.PoolReserve = 32<<20, RecoveryReserve(testConfig())
	c := newRClusterOn(t, tbl, sim.New(1, set))
	plantAll(c, func(p *replicaPlants) { p.writeOnLister = true })
	ch := chunkIn(pg0, 4, 0)
	for first := 0; first < core.BlocksPerChunk; first += 256 {
		var ws []core.RequestID
		for b := first; b < first+256; b++ {
			ws = append(ws, c.write(pg0, ch, uint32(b)*core.BlockSize, bytes.Repeat([]byte{byte(b%200 + 1)}, core.BlockSize)))
		}
		c.settle()
		for _, w := range ws {
			if rp := c.reply(w); rp.Status != StatusOK {
				t.Fatalf("write answered %+v", rp)
			}
		}
	}
	c.reps[1].plant.noRecovery = true
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 2)
		_, e := t.entry(pg0)
		e.Members = []Member{{Disk: 2}, {Disk: 1}, {Disk: 3}}
	}), true)
	w := c.write(pg0, ch, 0, bytes.Repeat([]byte{250}, core.BlockSize))
	c.until(w)
	for pool := c.s.Node(1).Pool(); ; {
		if _, err := pool.Alloc(core.BlockSize); err != nil {
			break
		}
	}
	c.reps[1].plant.noRecovery = false
	c.runFor(RetryAfter / 2)
	c.settle()
	for _, d := range []int{0, 2} {
		c.blockIs(d, ch, 0, 250)
		c.blockIs(d, ch, 1023, 1023%200+1)
		if x := c.listed(d, ch); x.ListedIn != 0 {
			t.Fatalf("disk %d holds %+v", d+1, x)
		}
	}
}

// A recovery read keeps at most recoveryFetches fetches in flight, so what it holds of the pool
// stays within RecoveryReserve however many extents its chunk has, and still reads every block.
func TestARecoveryReadFetchesAFewExtentsAtATime(t *testing.T) {
	h := newRecoveryHarness(t)
	for b := range 32 {
		h.sync(h.write(chunkC, uint32(2*b)*core.BlockSize, fill(core.BlockSize, byte(b+1)), 0))
	}
	id := h.id()
	h.s.Read(&h.ctx, Request{Pool: testPool, ID: id, Chunk: chunkC, Len: core.ChunkSize, Recover: true}, &h.out)
	h.take()
	most := 0
	for ok := true; ok; ok = h.step() {
		n := 0
		for _, f := range h.s.fetches {
			if f.lba != 0 && f.data != core.NoBuf {
				n++
			}
		}
		most = max(most, n)
	}
	r := h.reply(id)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	_, got := mapOf(t, h.pool.Bytes(r.Buf))
	h.pool.Free(r.Buf)
	for b := range 32 {
		if got[uint16(2*b)] != byte(b+1) {
			t.Fatalf("block %d of the image holds %d", 2*b, got[uint16(2*b)])
		}
	}
	if len(got) != 32 || most > recoveryFetches {
		t.Fatalf("an image of %d blocks, read with %d fetches in flight at once", len(got), most)
	}
}

// One recovery read at a time takes the pool's reserve: with the room outside it full, a second
// read at once is refused rather than share it, to come back at the next retry, and a read after
// the first ended finds the reserve again.
func TestOneRecoveryReadAtATimeTakesTheReserve(t *testing.T) {
	geo, err := disklog.GeometryFor(diskBytes)
	if err != nil {
		t.Fatal(err)
	}
	cfg := testConfig()
	h := newHarnessReserving(t, cfg, geo, RecoveryReserve(cfg))
	h.s.SetSessions(SessionTable{Next: 1})
	h.sync(h.write(chunkC, 0, fill(core.BlockSize, 3), 0))
	var full []core.IOBuf
	for {
		b, err := h.pool.Alloc(core.BlockSize)
		if err != nil {
			break
		}
		full = append(full, b)
	}
	read := func() uint64 {
		id := h.id()
		h.s.Read(&h.ctx, Request{Pool: testPool, ID: id, Chunk: chunkC, Len: core.ChunkSize, Recover: true}, &h.out)
		return id
	}
	first, second := read(), read()
	h.take()
	for h.step() {
	}
	if r := h.reply(first); r.Err != nil {
		t.Fatalf("the first read: %v", r.Err)
	} else {
		h.pool.Free(r.Buf)
	}
	if r := h.reply(second); !errors.Is(r.Err, core.ErrPoolExhausted) {
		t.Fatalf("the second read, at once: %v", r.Err)
	}
	third := read()
	h.take()
	for h.step() {
	}
	if r := h.reply(third); r.Err != nil {
		t.Fatalf("a read once the first ended: %v", r.Err)
	} else {
		h.pool.Free(r.Buf)
	}
	for _, b := range full {
		h.pool.Free(b)
	}
}
