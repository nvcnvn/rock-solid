package chunkstore

import (
	"bytes"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// olderBesideLost has a write the store's index holds lie between two others of its lane. After its checkpoint come chunk 4's write behind it, a
// whole chunk, whose record lies in another lane, another write, and a merge step's checkpoint, which keeps the index's replay LSN. For one
// start a link error fails the reads of two headers, the older write's and that of lost. The start loses lost, as it must; the older write reads well after.
func olderBesideLost(t *testing.T, lost core.ChunkID) {
	cfg := testConfig()
	cfg.HeaderCache = 0
	h := newHarnessOn(t, cfg, slotGeometry)
	older := chunk(2)
	h.sync(h.write(chunk(1), 0, fill(core.BlockSize, 0x10), 0))
	h.sync(h.write(older, 0, fill(core.BlockSize, 0x11), 0))
	h.s.beginCheckpoint(&h.ctx, true, &h.out)
	h.take()
	h.settle()
	h.sync(h.write(chunk(4), 0, fill(core.BlockSize, 0x44), 0))
	h.sync(h.write(chunkC, 0, pattern(1, core.ChunkSize), 0))
	h.sync(h.write(chunk(5), 0, fill(core.BlockSize, 0x55), 0))
	h.s.beginCheckpoint(&h.ctx, false, &h.out)
	h.take()
	h.settle()
	openSegment(h, chunk(3))
	a, _ := h.s.Index().Lookup(testPool, older, 0)
	w, _ := h.s.Index().Lookup(testPool, lost, 0)
	down := true
	h.disk.Inject(sim.Fault{Effect: sim.FailIO, When: func(op sim.DiskOp, _ *core.Rand) bool {
		covers := func(l core.LBA) bool { return op.LBA <= l && l < op.LBA+core.LBA(op.Blocks) }
		return down && op.Kind == core.ActDiskRead && (covers(a.Header) || covers(w.Header))
	}})
	h.inv.Off(invReplay)
	h.inv.Off(invReads)
	h.inv.Off(invAcked)
	h.crashIf = nil
	h.disk.Crash(func(int, core.LBA) bool { return false })
	h.recoverStore(disklog.ModeOpen)
	if h.s.Err() != nil || h.s.LostLSN() == 0 {
		t.Fatalf("the store opens with %v, lost LSN %d; want one lost", h.s.Err(), h.s.LostLSN())
	}
	down = false
	id := h.read(older, 0, core.BlockSize)
	h.settle()
	if rp := h.reply(id); rp.Err != nil || !bytes.Equal(h.ctx.Pool.Bytes(rp.Buf)[:core.BlockSize], fill(core.BlockSize, 0x11)) {
		t.Fatalf("a read of the older write, whose block and header the disk held whole: %v", rp.Err)
	}
}

func TestAWriteBetweenTwoOthersReadsAfterAStartThatCouldNotReadItsHeader(t *testing.T) {
	olderBesideLost(t, chunkC)
}

// Nothing on the disk tells the place of the older write from that of the write behind it, which is lost: the store's index does.
func TestAWriteInFrontOfALostOneReadsAfterAStartThatCouldNotReadEitherHeader(t *testing.T) {
	olderBesideLost(t, chunk(4))
}

// openSegment writes c until a segment opens, whose header names the newest manifest.
func openSegment(h *harness, c core.ChunkID) {
	for i := byte(0); i < 40; i++ {
		h.sync(h.write(c, 0, fill(120*core.BlockSize, 0x33+i), 0))
	}
}

// lostStart restarts the store without the writes a power cut took, and fails the test unless it opens past lost record lsn, 0 for any, or if it wrote to a
// block of keep. A write whose header is damaged is not served.
func lostStart(t *testing.T, h *harness, lsn uint64, damaged core.ChunkID, keep ...core.LBA) uint64 {
	t.Helper()
	was := make([][]byte, len(keep))
	for i, l := range keep {
		was[i] = h.disk.Read(l, 1)
	}
	restart(h)
	if h.s.Err() != nil || h.s.LostLSN() == 0 || lsn != 0 && h.s.LostLSN() != lsn {
		t.Fatalf("the store opens with %v, lost LSN %d; want LSN %d lost", h.s.Err(), h.s.LostLSN(), lsn)
	}
	for i, l := range keep {
		if !bytes.Equal(h.disk.Read(l, 1), was[i]) {
			t.Fatalf("a start wrote over the header at block %d, which the index sends reads to", l)
		}
	}
	if len(keep) > 0 {
		id := h.read(damaged, 0, core.BlockSize)
		h.settle()
		if rp := h.reply(id); rp.Err == nil {
			t.Fatal("a read is served from a record whose header is damaged")
		}
	}
	return h.s.LostLSN()
}

// A start took a record for lost and wrote its dead header. Then the header of the write in front of it rots, so that its place may have held the lost one as
// far as the disk tells. The store's index sends reads to that write, so no start writes over its header (#627).
func TestARottedHeaderInUseTakesNoDeadHeaderOfALostRecordBehindIt(t *testing.T) {
	cfg := testConfig()
	cfg.HeaderCache = 0
	h := newHarnessOn(t, cfg, slotGeometry)
	h.sync(h.write(chunk(1), 0, fill(core.BlockSize, 0x10), 0))
	h.sync(h.write(chunk(2), 0, fill(core.BlockSize, 0x11), 0))
	h.s.beginCheckpoint(&h.ctx, true, &h.out)
	h.take()
	h.settle()
	h.sync(h.write(chunk(4), 0, fill(core.BlockSize, 0x44), 0))
	h.sync(h.write(chunk(5), 0, fill(core.BlockSize, 0x55), 0))
	openSegment(h, chunk(3))
	h.inv.Off(invReplay)
	h.inv.Off(invReads)
	h.inv.Off(invAcked)
	older, _ := h.s.Index().Lookup(testPool, chunk(2), 0)
	lost, _ := h.s.Index().Lookup(testPool, chunk(4), 0)
	disklogtest.RotHeader(h.disk, lost.Header, 60, 1)
	lsn := lostStart(t, h, 0, chunk(2))
	disklogtest.RotHeader(h.disk, older.Header, 60, 1)
	for range 3 {
		lostStart(t, h, lsn, chunk(2), older.Header)
	}
}

// newerThanReplayed is a store whose index holds a write of chunk 3 while its replay LSN is that of the record before, a write of chunk 2, and where the
// headers of the two are: one record held the write and the first part of another, and a checkpoint flushed the index before the rest of that was durable.
func newerThanReplayed(t *testing.T) (*harness, []core.LBA) {
	t.Helper()
	cfg := testConfig()
	cfg.HeaderCache = 0
	cfg.Log.MaxRecordBytes = 16 * core.BlockSize
	h := newHarnessOn(t, cfg, slotGeometry)
	h.changed = true
	h.sync(h.persist(0, 1, 3, nil))
	h.sync(h.numbered(chunk(1), 0, 1, MakeVersion(3, 1), 1))
	h.numbered(chunk(2), 0, 1, MakeVersion(3, 1), 2)
	h.numbered(chunk(3), 0, 1, MakeVersion(3, 1), 3) // waits for the round before with the next one, and shares its record
	h.numbered(chunk(5), 0, 48, MakeVersion(3, 1), 5)
	mapped := func(c core.ChunkID) core.LBA {
		x, _ := h.s.Index().Lookup(testPool, c, 0)
		return x.Header
	}
	for mapped(chunk(3)) == 0 && h.step() {
	}
	h.s.beginCheckpoint(&h.ctx, true, &h.out)
	h.take()
	h.settle()
	for i := range byte(40) {
		h.sync(h.numbered(chunk(4), 0, 120, MakeVersion(3, 1+uint32(i)), 4)) // until a segment opens, whose header names the manifest
	}
	at := []core.LBA{mapped(chunk(2)), mapped(chunk(3))}
	h.inv.Off(invReplay)
	h.inv.Off(invReads)
	h.inv.Off(invAcked)
	return h, at
}

// The headers of both rot. The store opens at each start, says that the first record is lost, and serves nothing from it.
func TestALostRecordNewerThanTheIndexesReplayLSNIsLostAtEachStart(t *testing.T) {
	h, at := newerThanReplayed(t)
	for _, l := range at {
		disklogtest.RotHeader(h.disk, l, 60, 1)
	}
	lsn := uint64(0)
	for range 3 {
		lsn = lostStart(t, h, lsn, chunk(3), at...)
		if lsn != h.s.replayLSN+1 {
			t.Fatalf("LSN %d is lost, and the index's replay LSN is %d; want the one behind it", lsn, h.s.replayLSN)
		}
	}
}

// The headers of both read damaged at one start, a write follows, and from then on the lost record's reads well: the store ends as one whose headers never did.
func TestALostRecordThatReadsWellLaterChangesNothingWrittenSince(t *testing.T) {
	ends := func(heals ...int) (said []string) {
		h, at := newerThanReplayed(t)
		h.inv.Off(invMove)
		was := [][]byte{bytes.Clone(h.disk.Read(at[0], 1)), bytes.Clone(h.disk.Read(at[1], 1))}
		if heals == nil {
			restart(h)
		} else {
			for _, l := range at {
				disklogtest.RotHeader(h.disk, l, 60, 1)
			}
			lostStart(t, h, 0, chunk(3), at...)
		}
		h.sync(h.numbered(chunk(3), 0, 1, MakeVersion(3, 60), 0x77))
		for _, i := range heals {
			h.disk.Put(at[i], was[i])
		}
		for range 3 {
			restart(h)
			id := h.read(chunk(3), 0, core.BlockSize)
			h.settle()
			e, _ := h.s.Index().Lookup(testPool, chunk(3), 0)
			said = append(said, fmt.Sprintf("store %v, lost %d, read %v, maps %+v, unsettled %v", h.s.Err(), h.s.LostLSN(), h.reply(id).Err, e, chunksOf(h.s.Unsettled(nil))))
		}
		return said
	}
	want := ends()
	for _, heals := range [][]int{{1}, {0, 1}} {
		if got := ends(heals...); !slices.Equal(got, want) {
			t.Errorf("headers %v read well again: %q, want as never damaged: %q", heals, got, want)
		}
	}
}
