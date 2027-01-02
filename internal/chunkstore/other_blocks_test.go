package chunkstore

import (
	"bytes"
	"errors"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// misplace has st's index store the blocks it stores of c where those of other lie, as after c's own went to other while an index that
// still names them came back. The other chunk's record and checksums are sound.
func misplace(t *testing.T, st *Store, c, other core.ChunkID, first uint16) {
	t.Helper()
	e, ok := st.ix.Lookup(testPool, c, first)
	o, ook := st.ix.Lookup(testPool, other, first)
	if !ok || !ook || e.First != o.First || e.Count != o.Count || o.LBA == 0 {
		t.Fatalf("the chunks are stored as %+v and %+v", e, o)
	}
	e.LBA, e.Header = o.LBA, o.Header
	st.ix.insert(testPool, c, e, true)
	st.ix.note(e.Header, int(e.Count))
	st.reportLive()
}

// Two chunks of four blocks each, whose disk d takes the first for the second.
func misplacedOn(t *testing.T, edit func(*Config), disks ...int) (*rcluster, core.ChunkID) {
	c := newRClusterWith(t, rtable(4, 2), sim.New(1, sim.DefaultSettings()), edit)
	ch, other := chunkIn(pg0, 4, 0), chunkIn(pg0, 4, 1)
	c.writeWhole(pg0, ch, 0, 4, 0xaa)
	c.writeWhole(pg0, other, 0, 4, 0x77)
	for _, d := range disks {
		misplace(t, c.reps[d].Store(), ch, other, 0)
	}
	return c, ch
}

func TestAReadWhoseDiskHoldsAnotherChunksBlocksGetsItsOwn(t *testing.T) {
	t.Parallel()
	c, ch := misplacedOn(t, scrubbing(0), 0, 1)
	p := c.primary(pg0)
	if got := c.readNow(pg0, ch, 0, 4*core.BlockSize); !bytes.Equal(got, fill(4*core.BlockSize, 0xaa)) {
		t.Fatalf("the read answered % x...", got[:8])
	}
	c.settle()
	st := c.reps[p].Store()
	if _, sums := st.Errors(); sums.N != 1 || st.RepairStats() != (RepairStats{Repaired: 4}) {
		t.Fatalf("%d checksum failures, %+v", sums.N, st.RepairStats())
	}
	c.blockIs(p, ch, 3, 0xaa)
	if err := st.ix.Check(); err != nil {
		t.Fatal(err)
	}
}

func TestAWriteOfPartOfABlockMergesNoOtherChunksBytes(t *testing.T) {
	t.Parallel()
	c, ch := misplacedOn(t, scrubbing(0), 0, 1, 2)
	w := c.write(pg0, ch, 100, []byte{1})
	c.settle()
	if rp := c.reply(w); rp.Status == StatusOK {
		t.Fatal("a write into a block no disk can read was acknowledged")
	}
	c, ch = misplacedOn(t, scrubbing(0), 0, 1)
	w = c.write(pg0, ch, 100, []byte{1})
	c.until(w)
	want := fill(core.BlockSize, 0xaa)
	want[100] = 1
	if got := c.readNow(pg0, ch, 0, core.BlockSize); !bytes.Equal(got, want) {
		t.Fatalf("the block reads % x... after the write, % x around it", got[:8], got[98:103])
	}
}

func TestABlockOnlyOtherChunksBytesStandForFailsItsRead(t *testing.T) {
	t.Parallel()
	c, ch := misplacedOn(t, scrubbing(0), 0, 1, 2)
	p := c.primary(pg0)
	id := c.read(pg0, ch, 0, core.BlockSize, p)
	c.until(id)
	if rp := c.reply(id); rp.Status == StatusOK {
		t.Fatalf("the read answered %+v", rp)
	}
}

func TestTheScrubRepairsABlockThatIsAnotherChunks(t *testing.T) {
	t.Parallel()
	const m = 1
	c, ch := misplacedOn(t, scrubbing(20_000_000), m)
	if c.primary(pg0) == m {
		t.Fatal("the disk is the primary, whose reads would repair it too")
	}
	c.runFor(45_000_000)
	st := c.reps[m].Store()
	if sc := st.ScrubStats(); sc.Passes == 0 || st.RepairStats() != (RepairStats{Repaired: 4}) {
		t.Fatalf("scrub %+v, repair %+v", sc, st.RepairStats())
	}
	c.blockIs(m, ch, 2, 0xaa)
}

// A member that comes back is refilled with the chunk's own bytes, whichever disks hold another's in their place.
func TestARefillTakesNoOtherChunksBytes(t *testing.T) {
	t.Parallel()
	c, ch := misplacedOn(t, scrubbing(0))
	other := chunkIn(pg0, 4, 1)
	p := c.primary(pg0)
	m := (p + 1) % 3
	id := c.reps[m].Disk()
	c.publish(c.next(func(t *Table) { mark(t, pg0, id, MarkDown) }), true)
	c.writeWhole(pg0, ch, 0, 4, 0xab)
	c.writeWhole(pg0, other, 0, 4, 0x77)
	misplace(t, c.reps[p].Store(), ch, other, 0)
	c.publish(c.next(func(t *Table) { mark(t, pg0, id, MarkUp) }), true)
	c.runFor(4 * RetryAfter)
	c.settle()
	if x := c.listed(m, ch); x.ListedIn != 0 {
		t.Fatalf("disk %d still lists the chunk: %+v", id, x)
	}
	c.blockIs(m, ch, 1, 0xab)
}

// The cleaner copies a block under the name its record gives it, and frees no segment a map still names.
func TestTheCleanerLeavesAnotherChunksBlockUnreadable(t *testing.T) {
	t.Parallel()
	h := newHarness(t, cleanConfig())
	h.inv.Off(invReads)
	h.inv.Off(invReplay)
	h.inv.Off(invAcked)
	h.sync(h.write(chunkC, 0, fill(4*core.BlockSize, 0xaa), 0))
	h.sync(h.write(chunk(7), 0, fill(4*core.BlockSize, 0x77), 0))
	openSegment(h, chunk(3))
	misplace(t, h.s, chunkC, chunk(7), 0)
	was, _ := h.s.ix.Lookup(testPool, chunk(7), 0)
	h.clean(int(h.s.sb.SegmentCount))
	if now, _ := h.s.ix.Lookup(testPool, chunk(7), 0); now.LBA == was.LBA {
		t.Fatal("the cleaner moved nothing")
	}
	h.failsSum(chunkC)
}

func TestAChunkSlotOfAnotherChunkIsNotRead(t *testing.T) {
	t.Parallel()
	h := newHarnessOn(t, testConfig(), slotGeometry)
	h.inv.Off(invReads)
	h.sync(h.write(chunkC, 0, fill(core.ChunkSize, 0xaa), 0))
	h.sync(h.write(chunk(7), 0, fill(core.ChunkSize, 0x77), 0))
	if e, _ := h.s.ix.Lookup(testPool, chunkC, 0); e.LBA/core.LBA(h.s.sb.SegmentBlocks) == e.Header/core.LBA(h.s.sb.SegmentBlocks) {
		t.Fatalf("the chunk took no slot: %+v", e)
	}
	misplace(t, h.s, chunkC, chunk(7), 0)
	h.failsSum(chunkC)
}

func (h *harness) failsSum(c core.ChunkID) {
	h.t.Helper()
	id := h.read(c, 0, core.BlockSize)
	h.settle()
	if rp := h.reply(id); !errors.Is(rp.Err, disklog.ErrBadChecksum) {
		h.t.Fatalf("a read of a block stored where another chunk's lies: %v", rp.Err)
	}
}
