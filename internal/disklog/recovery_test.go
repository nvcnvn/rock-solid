package disklog_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
)

func (h *harness) put(s disklog.Stream, it disklog.Item) {
	h.t.Helper()
	h.submit(s, it)
	h.run()
}

func (h *harness) wantLSNs(res *recovered, want []uint64) {
	h.t.Helper()
	if got := res.lsns(); !slices.Equal(got, want) {
		h.t.Fatalf("replayed LSNs %v, want %v", got, want)
	}
	if n := uint64(len(want)); n > 0 && res.durable != want[n-1] {
		h.t.Fatalf("durable LSN %d, want %d", res.durable, want[n-1])
	}
}

// misplace rewrites the record header at lba to name another block, its checksum fixed, as a misdirected write or a
// replay bug leaves it: it no longer names its place, and unlike rot there, which checks once the place is set back,
// replay cannot tell it from a missing record and finds the log corrupt.
func misplace(h *harness, lba core.LBA) {
	b := h.read(lba, 1)
	b[13] ^= 1
	disklog.FixRecordCRC(b)
	h.disk.Put(lba, b)
}

// wantLostOrCorrupt fails the test unless recovery passed lsn as a lost record or found the log
// corrupt there, as for a damaged header whichever byte of its prelude the damage hit.
func wantLostOrCorrupt(t testing.TB, res *recovered, lsn uint64) {
	t.Helper()
	if res.err == nil && res.lost == lsn {
		return
	}
	wantCorrupt(t, res, lsn)
}

func wantCorrupt(t testing.TB, res *recovered, lsn uint64) {
	t.Helper()
	var ce *disklog.CorruptError
	if !errors.As(res.err, &ce) || ce.LSN != lsn {
		t.Fatalf("recovery: %v, want Corrupt(LSN %d)", res.err, lsn)
	}
}

// reformat formats the harness's disk again as another log, as reusing a disk does.
func (h *harness) reformat(logID uint64) {
	h.t.Helper()
	h.resetIO()
	h.crashed = crashedRounds{}
	h.logID = logID
	var err error
	h.log, err = disklog.Format(&h.ctx, h.cfg, disklog.Superblock{LogID: logID, Geometry: h.geo}, h.formatIO(), &h.out)
	if err != nil {
		h.t.Fatal(err)
	}
	h.own = h.pool.Live()
	h.absorb()
	h.run()
	h.trace, h.trims, h.trimAt = nil, nil, nil
}

// twoBlockWrites writes n 2-block records, each one round, to chunks 0.. with versions 1...
func (h *harness) twoBlockWrites(n int) {
	h.t.Helper()
	for i := range n {
		h.put(disklog.Hot, h.chunkWrite(uint32(i), 0, 2, uint64(i+1)))
	}
	h.trace = nil
}

func TestRecoverEmptyLog(t *testing.T) {
	h := formatted(t, gib, testConfig(0))
	res := h.reopen()
	if len(res.replayed) != 0 || res.durable != 0 || !res.manifest.IsNone() || len(res.index) != 0 {
		t.Fatalf("empty log recovered %+v", res)
	}
	h.put(disklog.Hot, h.chunkWrite(0, 0, 1, 1))
	if d := h.eventsOf(disklog.Durable); len(d) != 1 || h.view(d[0].LSN) != 1 {
		t.Fatalf("first write after recovery: %+v", d)
	}
	h.close()
}

func TestRecoverAllZeroDiskIsNotFormatted(t *testing.T) {
	h := blankHarness(t, gib, 1<<20, testConfig(0))
	if res := h.recover(disklog.ModeOpen); !errors.Is(res.err, disklog.ErrNotFormatted) {
		t.Fatalf("all-zero disk: %v", res.err)
	}
}

func TestRecoverReformattedDisk(t *testing.T) {
	h := formatted(t, gib, testConfig(0))
	h.logID = 3
	h.twoBlockWrites(6)
	h.put(disklog.Cold, h.blob(disklog.BlobRaftEntries, 9, 100, 1))
	h.reformat(4)
	n := newNode(h, 0)
	h.put(disklog.Hot, h.chunkWrite(0, 0, 1, 1))
	res := h.reopen()
	h.wantLSNs(res, []uint64{1})
	if h.rec != nil || h.log.Superblock().LogID != 4 {
		t.Fatalf("recovered log %+v", h.log.Superblock())
	}
	if free := disklog.FreeSegments(h.log); free != int(h.geo.SegmentCount)-2 {
		t.Fatalf("%d of %d segments free, want all but segment 0 and the new log's", free, h.geo.SegmentCount-1)
	}
	h.wantModel("index", res.index, n.live)
	h.readBack(res.index)
}

func xorBlock(h *harness, lba core.LBA, mask byte) {
	b := h.read(lba, 1)
	for i := range b {
		b[i] ^= mask
	}
	h.disk.Put(lba, b)
}

func TestRecoverOverwritesATornTail(t *testing.T) {
	h := formatted(t, gib, testConfig(0))
	n := newNode(h, 0)
	h.twoBlockWrites(10)
	h.submit(disklog.Hot, h.chunkWrite(10, 0, 4, 11))
	h.wantTrace("write 95+5 io124", "fsync io125")
	h.step(0)
	h.crashLanding(95, 97, 99)
	res := h.reopen()
	h.wantLSNs(res, lsnRange(1, 10))
	if b := h.read(95, 1); !isZeroBlock(b) && string(b[:4]) != "RSRD" {
		t.Fatal("the torn record's header was neither erased nor marked in doubt")
	}
	n.live = res.index
	for i := range 5 {
		h.put(disklog.Hot, h.chunkWrite(uint32(20+i), 0, 1, uint64(100+i)))
	}
	res = h.reopen()
	h.wantLSNs(res, lsnRange(1, 15))
	h.wantModel("index", res.index, n.live)
	h.readBack(res.index)
}

func isZeroBlock(b []byte) bool { return !slices.ContainsFunc(b, func(c byte) bool { return c != 0 }) }

func TestRecoverExactlyFullSegment(t *testing.T) {
	h := formatted(t, gib, testConfig(0))
	n := newNode(h, 0)
	h.twoBlockWrites(21)
	if last := h.eventsOf(disklog.Durable)[20]; last.Segment != 1 || last.Block != 61 {
		t.Fatalf("record 21 at segment %d block %d, want segment 1 block 61", last.Segment, last.Block)
	}
	n.live = h.reopen().index
	h.put(disklog.Hot, h.chunkWrite(21, 0, 2, 22))
	if d := h.eventsOf(disklog.Durable); len(d) != 1 || h.view(d[0].LSN) != 22 || d[0].Segment != 2 {
		t.Fatalf("record 22: %+v", d)
	}
	for i := range 8 {
		h.put(disklog.Hot, h.chunkWrite(uint32(22+i), 0, 2, uint64(23+i)))
	}
	res := h.reopen()
	h.wantLSNs(res, lsnRange(1, 30))
	h.wantModel("index", res.index, n.live)
}

func TestRecoverCrashInTheRoundThatOpensASegment(t *testing.T) {
	t.Parallel()
	for _, header := range []bool{false, true} {
		for _, record := range []bool{false, true} {
			h := formatted(t, gib, testConfig(0))
			n := newNode(h, 0)
			h.twoBlockWrites(21)
			h.submit(disklog.Hot, h.chunkWrite(21, 0, 2, 22))
			h.wantTrace("write 128+4 io146", "fsync io147")
			h.step(0)
			var landed []core.LBA
			if header {
				landed = append(landed, 128)
			}
			if record {
				landed = append(landed, 129, 130, 131)
			}
			h.crashLanding(landed...)
			res := h.reopen()
			last := uint64(21)
			if header && record {
				last = 22
			}
			h.wantLSNs(res, lsnRange(1, last))
			if record && !header && string(h.read(129, 1)[:4]) == "RSRC" {
				t.Fatal("the record of a segment whose header never landed was not dropped")
			}
			wantUsage := []disklog.SegmentUsage{{Segment: 1, State: disklog.SegmentUsed, Live: 42, Newest: 21}}
			if header {
				wantUsage = append(wantUsage, disklog.SegmentUsage{Segment: 2, State: disklog.SegmentUsed})
				if record {
					wantUsage[1].Live, wantUsage[1].Newest = 2, 22
				}
			}
			if got := disklog.SegmentUsageOf(h.log); !h.sameUsage(got, wantUsage) {
				t.Fatalf("header %v, record %v: usage %+v, want %+v", header, record, got, wantUsage)
			}
			n.live = res.index
			h.put(disklog.Hot, h.chunkWrite(30, 0, 1, 99))
			if sh := h.segmentHeader(h.laneOpen("hot")); (sh.Seq == 2) != (header && record) {
				t.Fatalf("header %v, record %v: the lane's segment has seq %d, want 2 where its round landed whole, and another where the segment is opened anew", header, record, sh.Seq)
			}
			res = h.reopen()
			h.wantLSNs(res, lsnRange(1, last+1))
			h.wantModel("index", res.index, n.live)
			h.readBack(res.index)
		}
	}
}

func TestRecoverTornRecordLeftInTheOtherStream(t *testing.T) {
	h := formatted(t, gib, testConfig(0))
	n := newNode(h, 0)
	h.twoBlockWrites(2)
	h.submit(disklog.Cold, h.blob(disklog.BlobRaftEntries, 9, 3*core.BlockSize, 1))
	h.wantTrace("write 128+5 io108", "fsync io109")
	h.step(0)
	h.crashLanding(128, 129)
	res := h.reopen()
	h.wantLSNs(res, lsnRange(1, 2))
	if !isZeroBlock(h.read(129, 1)) {
		t.Fatal("the torn cold record's header was not erased")
	}
	n.live = res.index
	h.put(disklog.Hot, h.chunkWrite(5, 0, 1, 5))
	if d := h.eventsOf(disklog.Durable); len(d) != 1 || h.view(d[0].LSN) != 3 || d[0].Segment != 1 {
		t.Fatalf("next hot write: %+v", d)
	}
	res = h.reopen()
	h.wantLSNs(res, lsnRange(1, 3))
	h.wantModel("open", res.index, n.live)
	reb := h.recover(disklog.ModeRebuild)
	h.wantLSNs(reb, lsnRange(1, 3))
	h.wantModel("rebuild", reb.index, n.live)
}

func TestRecoverReadErrorsOnBothSuperblocks(t *testing.T) {
	h := formatted(t, gib, testConfig(0))
	h.twoBlockWrites(1)
	h.disk.FailReads(0, 63)
	if res := h.recover(disklog.ModeOpen); !errors.Is(res.err, core.DiskIO) {
		t.Fatalf("both superblocks unreadable: %v", res.err)
	}
}

// A segment header that fails its read is damaged, as one that fails its checksum is: the segment
// is read in full, and its durable records past the replay point make the log corrupt.
func TestRecoverReadErrorInASegmentHeaderIsCorruption(t *testing.T) {
	h := formatted(t, gib, testConfig(0))
	h.twoBlockWrites(3)
	h.disk.FailReads(h.geo.LBA(1, 0))
	wantCorrupt(t, h.recover(disklog.ModeOpen), 1)
}

func TestRecoverManySegmentsEveryLane(t *testing.T) {
	cfg := testConfig(4)
	cfg.MergeWorkers = 4
	cfg.MaxReplayBytes = 64 * core.BlockSize
	h := formatted(t, 1<<16*core.BlockSize, cfg)
	n := newNode(h, 0)
	r := core.NewRand(7)
	merges := map[uint64]bool{}
	for i := range 200 {
		h.put(disklog.Hot, h.chunkWrite(uint32(r.Below(32)), uint16(r.Below(1000)), uint16(r.Range(1, 2)), uint64(i+1)))
		if i%5 == 4 {
			h.put(disklog.Cold, h.blob(disklog.BlobRaftEntries, 9, int(r.Range(1, h.log.MaxBlobBytes())), uint64(i)))
		}
		if i%3 == 2 {
			merges[h.putMerge(int(r.Range(1, 4)), runOwner, int(r.Range(1, h.log.MaxBlobBytes())), uint64(i)).LSN] = true
		}
		for n.step() {
			h.run()
		}
	}
	if n.checkpoints == 0 {
		t.Fatal("no checkpoint ran")
	}
	durable := h.acked()
	if last := h.eventsOf(disklog.Durable); last[len(last)-1].Segment < 20 {
		t.Fatalf("200 writes reached only segment %d", last[len(last)-1].Segment)
	}
	delivered := func(from uint64) []uint64 {
		return slices.DeleteFunc(lsnRange(from, durable), func(lsn uint64) bool { return merges[lsn] })
	}
	res := h.reopen()
	if got := res.lsns(); res.replayLSN == 0 || !slices.Equal(got, delivered(res.replayLSN+1)) || res.durable != durable {
		t.Fatalf("open replayed %v to LSN %d, want every record but the merges' after %d to %d", got, res.durable, res.replayLSN, durable)
	}
	h.wantModel("open", res.index, n.live)
	reb := h.recover(disklog.ModeRebuild)
	if got := reb.lsns(); !slices.Equal(got, delivered(1)) || reb.durable != durable {
		t.Fatalf("rebuild replayed %v to LSN %d, want every record but the merges' to %d", got, reb.durable, durable)
	}
	h.wantModel("rebuild", reb.index, n.live)
	h.readBack(res.index)
}

func TestRecoverUsesTheNewestNamedManifest(t *testing.T) {
	for _, limit := range []int{0, 512} {
		cfg := testConfig(0)
		cfg.MaxReplayBytes = 40 * core.BlockSize
		h := formatted(t, 1<<16*core.BlockSize, cfg)
		n := newNode(h, limit)
		r := core.NewRand(11)
		for i := range 120 {
			chunk := uint32(r.Below(16))
			if i%7 == 6 {
				h.submit(disklog.Hot, disklog.Item{Entry: disklog.PunchEntry(1, chunkOf(chunk), uint64(1000+i), 0, core.BlocksPerChunk)})
			} else {
				h.submit(disklog.Hot, h.chunkWrite(chunk, 0, uint16(r.Range(1, 4)), uint64(i+1)))
			}
			for {
				h.run()
				if !n.step() {
					break
				}
			}
		}
		if n.checkpoints < 5 {
			t.Fatalf("%d checkpoints", n.checkpoints)
		}
		res := h.reopen()
		if res.manifest.IsNone() || (res.pieces > 1) != (limit > 0) {
			t.Fatalf("piece limit %d: manifest %+v loaded in %d pieces", limit, res.manifest, res.pieces)
		}
		bound := h.cfg.MaxReplayBytes + 3*h.geo.SegmentBytes()
		if got := res.replayedBytes; got > bound {
			t.Fatalf("replayed %d bytes, bound %d", got, bound)
		}
		if reads := res.replayReads; reads > bound+4*h.geo.SegmentBytes() {
			t.Fatalf("replay read %d bytes, bound %d plus a segment per stream before the replay point and the rest of each open one", reads, bound)
		}
		h.wantModel("open", res.index, n.live)
		reb := h.recover(disklog.ModeRebuild)
		h.wantModel("rebuild", reb.index, n.live)
		h.readBack(res.index)
	}
}

// TestRecoverManifestInPieces loads a snapshot and an edit written in pieces, and recovers
// from the manifest before one whose last piece never landed or that no segment header names.
func TestRecoverManifestInPieces(t *testing.T) {
	t.Parallel()
	h := formatted(t, gib, testConfig(3))
	for i := range 3 {
		h.put(disklog.Hot, h.chunkWrite(uint32(i), 0, 1, uint64(i+1)))
	}
	begin := func(carried []disklog.BlobRef, runs int) {
		if err := h.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: runOwner, ReplayLSN: h.acked(), Runs: carried}}); err != nil {
			t.Fatal(err)
		}
		for i := range runs {
			it := h.blob(disklog.BlobRun, runOwner, 1, uint64(i))
			if _, err := h.log.CheckpointPiece(&h.ctx, runOwner, it.Buf, 1, true, &h.out); err != nil {
				t.Fatal(err)
			}
			h.absorb()
		}
		if err := h.log.EndCheckpoint(&h.ctx, &h.out); err != nil {
			t.Fatal(err)
		}
		h.absorb()
	}
	crashBeforeLastPiece := func() {
		for len(h.pending) > 0 {
			if a := h.pending[0].act; a.Kind == core.ActDiskWrite && h.lastManifestPieceIn(a) {
				break
			}
			h.step(0)
		}
		h.crashLanding()
	}
	wantLoaded := func(name string, pos disklog.ManifestPos, written disklog.Manifest) *recovered {
		t.Helper()
		res := h.reopen()
		if res.manifest != pos || !manifestsEqual(res.loaded, written) {
			t.Fatalf("%s: recovered from %+v with %d runs, want %+v with %d", name, res.manifest, len(res.loaded.Indexes[0].Runs), pos, len(written.Indexes[0].Runs))
		}
		return res
	}

	begin(nil, 500)
	h.run()
	first := h.log.Manifest()
	written := h.readManifestAt(first)
	if c := h.readChain(posEvent(h, first)); len(c.bodies) != 1 || len(c.pieces[0]) == 0 {
		t.Fatalf("first manifest: %d manifests, %d earlier pieces; want a snapshot in pieces", len(c.bodies), len(c.pieces[0]))
	}
	for i := range 40 {
		h.put(disklog.Hot, h.chunkWrite(uint32(10+i), 0, 1, uint64(10+i)))
	}
	durable := h.acked()
	res := wantLoaded("snapshot", first, written)
	h.wantLSNs(res, lsnRange(written.Indexes[0].ReplayLSN+1, durable))

	begin(written.Indexes[0].Runs, 300)
	crashBeforeLastPiece()
	wantLoaded("a crash before an edit's last piece", first, written)

	begin(written.Indexes[0].Runs, 300)
	h.run()
	edit := h.log.Manifest()
	if c := h.readChain(posEvent(h, edit)); len(c.bodies) != 2 || len(c.pieces[1]) == 0 {
		t.Fatalf("second manifest: %d manifests, %d earlier pieces of its own; want an edit in pieces", len(c.bodies), len(c.pieces[1]))
	}
	h.nameManifest()
	written = h.readManifestAt(edit)
	wantLoaded("snapshot and edit", edit, written)

	h.log.RequestSnapshot()
	begin(written.Indexes[0].Runs, 10)
	h.run()
	if c := h.readChain(posEvent(h, h.log.Manifest())); len(c.bodies) != 1 {
		t.Fatalf("requested snapshot lists %d manifests", len(c.bodies))
	}
	h.crashLanding()
	wantLoaded("a crash before a segment header names a snapshot", edit, written)
}

// lastManifestPieceIn reports whether a write holds the record with a manifest's last piece.
func (h *harness) lastManifestPieceIn(a core.Action) bool {
	img := h.gather(a)
	for off := 0; off < len(img); off += core.BlockSize {
		at := a.LBA + core.LBA(off/core.BlockSize)
		seg, block := uint32(uint64(at)/uint64(h.geo.SegmentBlocks)), uint32(uint64(at)%uint64(h.geo.SegmentBlocks))
		if block == 0 {
			continue
		}
		hdr, err := disklog.DecodeHeader(img[off:], disklog.Place{LogID: h.logID, Seq: h.seqOf(a, seg, img), Offset: block}, h.geo.SegmentBlocks-block, nil)
		if err == nil && slices.ContainsFunc(hdr.Entries, func(e disklog.Entry) bool { return e.BlobKind == disklog.BlobManifest }) {
			return true
		}
	}
	return false
}

func (h *harness) gather(a core.Action) []byte {
	var img []byte
	for _, v := range a.Vec {
		img = append(img, h.pool.Bytes(v.Buf)[:v.Len]...)
	}
	return img
}

// seqOf is the segment sequence a write's records carry: from the segment header it
// starts with, or from the header already on disk.
func (h *harness) seqOf(a core.Action, seg uint32, img []byte) uint64 {
	if a.LBA == h.geo.LBA(seg, 0) {
		if sh, err := disklog.DecodeSegmentHeader(img); err == nil {
			return sh.Seq
		}
	}
	return h.segmentSeq(seg)
}

func TestRecoverReportsWhatIsLeftToReplay(t *testing.T) {
	t.Parallel()
	cfg := testConfig(0)
	cfg.MaxReplayBytes = 8 * core.BlockSize
	h := formatted(t, gib, cfg)
	h.put(disklog.Hot, h.chunkWrite(0, 0, 3, 1))
	h.put(disklog.Hot, h.chunkWrite(1, 0, 3, 2))
	h.reopen()
	if !h.log.CheckpointDue() || h.log.ReplayBytes() != 9*core.BlockSize {
		t.Fatalf("after recovery: due %v with %d bytes to replay, want 8 blocks and the start's own", h.log.CheckpointDue(), h.log.ReplayBytes())
	}
}

func TestRecoveryRefusesCallsOutOfStep(t *testing.T) {
	t.Parallel()
	h := formatted(t, gib, testConfig(0))
	h.twoBlockWrites(2)
	h.resetIO()
	var out disklog.Output
	if _, err := disklog.Recover(&h.ctx, disklog.Config{MaxRecordBytes: 1 << 20, CommitDepth: 1}, h.disk.Blocks(), disklog.ModeOpen, 1, &out); !errors.Is(err, disklog.ErrBadConfig) {
		t.Fatalf("no read depth: %v", err)
	}
	if _, err := disklog.Recover(&h.ctx, h.cfg, h.disk.Blocks(), 0, 1, &out); !errors.Is(err, disklog.ErrBadConfig) {
		t.Fatalf("no mode: %v", err)
	}
	rec, err := disklog.Recover(&h.ctx, h.cfg, h.disk.Blocks(), disklog.ModeOpen, firstIO, &h.out)
	if err != nil {
		t.Fatal(err)
	}
	h.rec = rec
	h.absorb()
	if err := rec.Replay(&h.ctx, &h.out); !errors.Is(err, disklog.ErrRecovering) {
		t.Fatalf("replay before the manifest: %v", err)
	}
	if _, err := rec.Log(&h.ctx); !errors.Is(err, disklog.ErrRecovering) {
		t.Fatalf("log before recovery ends: %v", err)
	}
	if err := rec.Close(&h.ctx); !errors.Is(err, disklog.ErrBusy) {
		t.Fatalf("close with a read in flight: %v", err)
	}
	h.run()
	if err := rec.ReadBlob(&h.ctx, disklog.BlobRef{Segment: 1, Block: 1, LSN: 2}, &h.out); err != nil {
		t.Fatal(err)
	}
	h.absorb()
	h.run()
	failed := h.eventsOf(disklog.RecoveryFailed)
	var ce *disklog.CorruptError
	if len(failed) != 1 || !errors.As(failed[0].Err, &ce) || ce.LSN != 2 {
		t.Fatalf("a reference to the wrong record: %+v", failed)
	}
	if err := rec.Replay(&h.ctx, &h.out); !errors.Is(err, disklog.ErrCorrupt) {
		t.Fatalf("replay after failing: %v", err)
	}
	if h.pool.Live() != 0 {
		t.Fatalf("%d buffers live after a failed recovery", h.pool.Live())
	}
}

func TestRecoverRejectsAnImplausibleHeaderLength(t *testing.T) {
	cfg := testConfig(0)
	cfg.NoTrim = true
	h := newHarness(t, 256*gib, 64<<20, cfg)
	h.run()
	for i := range 3 {
		h.put(disklog.Hot, h.chunkWrite(uint32(i), 0, 1, uint64(i+1)))
	}
	last := h.eventsOf(disklog.Durable)[2]
	disklogtest.RotHeader(h.disk, last.LBA, 7, 0x40)
	res := h.reopen()
	if got := res.lsns(); res.err != nil || res.lost != 3 || res.durable != 3 || !slices.Equal(got, lsnRange(1, 2)) {
		t.Fatalf("recovery %v replayed %v, lost %d, durable %d; want 1 and 2 replayed and LSN 3, its length rotted, lost", res.err, got, res.lost, res.durable)
	}
}

// An older release's start gives LSN 23 out again: of two records of it, the log's is the one that knows LSN 22 to be durable.
func TestRecoverTakesTheRecordOfAnLSNThatKnowsMoreDurable(t *testing.T) {
	cfg := older(testConfig(0))
	cfg.CommitDepth = 2
	h := formatted(t, gib, cfg)
	h.twoBlockWrites(21)
	disklog.AppendAnywhere(h.log)
	h.submit(disklog.Hot, h.chunkWrite(30, 0, 2, 30))
	h.submit(disklog.Hot, h.chunkWrite(31, 0, 1, 31))
	h.wantTrace("write 128+4 io146", "fsync io147", "write 132+2 io148")
	h.step(2)
	h.crashLanding(132, 133)
	h.wantLSNs(h.reopen(), lsnRange(1, 21))
	h.put(disklog.Hot, h.chunkWrite(32, 0, 1, 32))
	h.put(disklog.Cold, h.chunkWrite(33, 0, 1, 33))
	if sh := h.segmentHeader(2); sh.Seq != 2 {
		t.Fatalf("segment 2 reopened with seq %d", sh.Seq)
	}
	res := h.reopen()
	if h.wantLSNs(res, lsnRange(1, 23)); res.holds(31) || !res.holds(33) {
		t.Fatalf("%v; want the write acknowledged, not the dropped one of its LSN", res)
	}
}

// Behind the last record, one of its LSN that knows as much durable is corruption. One that knows less is a round an earlier start did not see, which counts as lost.
// An empty one held nothing. One that knows more is corruption too: no log writes that there, and nothing says which record is the log's.
func TestRecoverReportsADuplicateLSNInOneStream(t *testing.T) {
	cfg := testConfig(0)
	cfg.CommitDepth = 2
	h := formatted(t, gib, cfg)
	h.byLog = true
	h.reopen()
	own := h.log.DurableLSN() // an empty record
	h.twoBlockWrites(4)
	durable := h.eventsOf(disklog.Durable)
	last := durable[3]
	empty := core.LBA(0)
	for _, ev := range h.reopen().raw {
		if ev.LSN == own {
			empty = ev.LBA
		}
	}
	put := func(from, to core.LBA, lsn, names uint64) {
		img := h.read(from, 3)
		binary.LittleEndian.PutUint32(img[12:], last.Block+uint32(to-last.LBA))
		binary.LittleEndian.PutUint64(img[32:], lsn)
		binary.LittleEndian.PutUint64(img[48:], names)
		disklog.FixRecordCRC(img)
		h.disk.Put(to, img)
	}
	behind := func(from core.LBA, lsn, names uint64) *recovered {
		put(from, last.LBA+3, lsn, names)
		h.unbegun = true
		return h.recover(disklog.ModeOpen)
	}
	n := last.LSN
	wantCorrupt(t, behind(last.LBA, n, n-1), n)
	if res := behind(empty, n, n-2); res.err != nil || res.durable != n || len(res.outranked) > 0 {
		t.Errorf("an empty record that knows less is no loss: %v", res)
	}
	res := behind(durable[1].LBA, n-2, n-3)
	h.wantLSNs(res, lsnRange(1, n))
	if !slices.Equal(lsnsOf(res.outranked), []uint64{n - 2}) {
		t.Errorf("records %v count as lost, want %d", lsnsOf(res.outranked), n-2)
	}
	put(last.LBA, last.LBA, n, n-2)
	wantCorrupt(t, behind(last.LBA, n, n-1), n)
}

func TestRecoverRefusesToDropADurableManifest(t *testing.T) {
	cfg := testConfig(0)
	cfg.CommitDepth = 2
	h := formatted(t, gib, cfg)
	h.twoBlockWrites(21)
	r21 := h.eventsOf(disklog.Durable)[20]
	if err := h.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: indexOwner, ReplayLSN: 21}}); err != nil {
		t.Fatal(err)
	}
	if err := h.log.EndCheckpoint(&h.ctx, &h.out); err != nil {
		t.Fatal(err)
	}
	h.absorb()
	h.run()
	m := h.log.Manifest()
	if m.LSN != 22 {
		t.Fatalf("manifest %+v", m)
	}
	h.submit(disklog.Hot, h.chunkWrite(30, 0, 2, 30))
	h.step(0)
	h.crashLanding(h.geo.LBA(3, 0))
	misplace(h, r21.LBA)
	wantCorrupt(t, h.recover(disklog.ModeRebuild), 21)
	res := h.reopen()
	if res.durable != 22 || res.manifest != m {
		t.Fatalf("open recovered LSN %d from %+v", res.durable, res.manifest)
	}
}

func TestRecoverReadsSegmentHeadersManyAtATime(t *testing.T) {
	for _, depth := range []int{1, 4, 64} {
		cfg := testConfig(0)
		cfg.ReadDepth = depth
		h := formatted(t, gib, cfg)
		h.twoBlockWrites(2)
		h.reopen()
		if h.maxPending != depth {
			t.Fatalf("read depth %d: %d reads in flight at most", depth, h.maxPending)
		}
	}
}

func TestRecoveryThatEndsCorruptWritesNothing(t *testing.T) {
	cases := []struct {
		name   string
		damage func(h *harness)
		lsn    uint64
	}{
		{"none", func(*harness) {}, 0},
		{"a bit of segment 3's header", func(h *harness) { disklogtest.RotHeader(h.disk, 12, 30, 1) }, 3},
	}
	modes := []struct {
		name string
		mode disklog.Mode
	}{{"open", disklog.ModeOpen}, {"rebuild", disklog.ModeRebuild}}
	for _, c := range cases {
		for _, m := range modes {
			t.Run(c.name+", "+m.name, func(t *testing.T) {
				const blocks = 1024
				h := formatted(t, blocks*core.BlockSize, testConfig(0))
				for i := range 5 {
					h.put(disklog.Hot, h.chunkWrite(uint32(i), 0, 1, uint64(i+1)))
				}
				h.trace = nil
				h.submit(disklog.Hot, h.chunkWrite(5, 0, 1, 6))
				h.wantTrace("write 24+3 io114", "fsync io115")
				h.step(0)
				h.crashLanding(24, 25)
				c.damage(h)
				before := h.read(0, blocks)
				res := h.recover(m.mode)
				if c.lsn == 0 {
					if res.err != nil || !slices.ContainsFunc(res.trace, func(s string) bool { return strings.HasPrefix(s, "write ") }) {
						t.Fatalf("undamaged recovery: %v, trace %q; want it to erase the torn record", res.err, res.trace)
					}
					return
				}
				wantCorrupt(t, res, c.lsn)
				if i := slices.IndexFunc(res.trace, func(s string) bool { return !strings.HasPrefix(s, "read ") }); i >= 0 {
					t.Fatalf("a recovery that ends Corrupt sent %q", res.trace[i])
				}
				if h.disk.Unflushed() != 0 || !bytes.Equal(h.read(0, blocks), before) {
					t.Fatal("a recovery that ends Corrupt changed the disk")
				}
			})
		}
	}
}

// wantNoRecordIn checks that no block from lba to the end of its segment decodes as a record
// of this log at that place.
func (h *harness) wantNoRecordIn(lba core.LBA, n uint64) {
	h.t.Helper()
	for at := lba; at < lba+core.LBA(n); at++ {
		seg, block := uint32(uint64(at)/uint64(h.geo.SegmentBlocks)), uint32(uint64(at)%uint64(h.geo.SegmentBlocks))
		left := h.geo.SegmentBlocks - block
		place := disklog.Place{LogID: h.logID, Seq: h.segmentSeq(seg), Offset: block}
		if hdr, err := disklog.DecodeHeader(h.read(at, uint64(left)), place, left, nil); err == nil && !hdr.Doubt {
			h.t.Fatalf("LBA %d reads as LSN %d", at, hdr.Record.LSN)
		}
	}
}

func TestRecoverAfterAFailedWrite(t *testing.T) {
	t.Parallel()
	for _, depth := range []int{1, 2} {
		for _, headerLanded := range []bool{false, true} {
			t.Run(fmt.Sprintf("depth %d, header landed %v", depth, headerLanded), func(t *testing.T) {
				cfg := testConfig(0)
				cfg.CommitDepth = depth
				h := formatted(t, gib, cfg)
				n := newNode(h, 0)
				h.twoBlockWrites(3)
				a := h.submit(disklog.Hot, h.chunkWrite(3, 0, 2, 4))
				b := h.submit(disklog.Cold, h.chunkWrite(4, 0, 1, 5))
				c := h.submit(disklog.Hot, h.chunkWrite(5, 0, 1, 6))
				inDoubt, failed := []disklog.Ticket{a}, []disklog.Ticket{c, b}
				if depth == 2 {
					h.wantTrace("write 74+3 io110", "fsync io111", "write 128+3 io112")
					inDoubt, failed = []disklog.Ticket{a, b}, []disklog.Ticket{c}
				} else {
					h.wantTrace("write 74+3 io110", "fsync io111")
				}
				h.failWhen = func(act core.Action) core.DiskError {
					if act.IO != 110 {
						return core.DiskOK
					}
					if headerLanded {
						head := act
						head.Vec = act.Vec[:1]
						head.Len = uint64(act.Vec[0].Len)
						h.disk.Execute(h.pool, &head)
					}
					return core.DiskIO
				}
				h.run()
				h.failWhen = nil
				if d := h.eventsOf(disklog.Durable); len(d) != 3 {
					t.Fatalf("acknowledged %+v after a failed write", d[3:])
				}
				gotDoubt, gotFailed := h.eventsOf(disklog.InDoubt), h.eventsOf(disklog.Failed)
				if len(gotDoubt) != 1 || !slices.Equal(gotDoubt[0].Tickets, inDoubt) || len(gotFailed) != 1 || !slices.Equal(gotFailed[0].Tickets, failed) {
					t.Fatalf("events %+v", h.events)
				}
				res := h.reopen()
				h.wantLSNs(res, lsnRange(1, 3))
				h.wantModel("index", res.index, n.live)
				h.wantNoRecordIn(75, 2) // The start's first record is at 74.
				h.put(disklog.Hot, h.chunkWrite(9, 0, 1, 9))
				if d := h.eventsOf(disklog.Durable); len(d) != 1 || h.view(d[0].LSN) != 4 {
					t.Fatalf("next write after recovery: %+v", d)
				}
				res = h.reopen()
				h.wantLSNs(res, lsnRange(1, 4))
				h.wantModel("index", res.index, n.live)
				h.readBack(res.index)
			})
		}
	}
}

// failedFlush builds a 1,024-block log of three 1-block writes, then one round per commit
// depth whose write lands unflushed and whose first flush fails.
func failedFlush(t *testing.T, depth int) (*harness, *node) {
	t.Helper()
	cfg := testConfig(0)
	cfg.CommitDepth = depth
	h := formatted(t, 1024*core.BlockSize, cfg)
	n := newNode(h, 0)
	h.watch(n.live)
	for i := range 3 {
		h.put(disklog.Hot, h.chunkWrite(uint32(i), 0, 1, uint64(i+1)))
	}
	h.trace = nil
	h.submit(disklog.Hot, h.chunkWrite(3, 0, 1, 4))
	h.submit(disklog.Cold, h.chunkWrite(4, 0, 1, 5))
	h.failIO[111] = core.DiskIO
	if depth == 2 {
		h.wantTrace("write 16+3 io110", "fsync io111", "write 20+3 io112")
		h.step(0)
		h.step(1)
		h.wantTrace("write 16+3 io110", "fsync io111", "write 20+3 io112", "fsync io113")
	} else {
		h.wantTrace("write 16+3 io110", "fsync io111")
		h.step(0)
	}
	h.step(0)
	clear(h.failIO)
	return h, n
}

func TestRecoverAfterAFailedFlush(t *testing.T) {
	t.Parallel()
	for _, depth := range []int{1, 2} {
		h, _ := failedFlush(t, depth)
		if d := h.eventsOf(disklog.Durable); len(d) != 3 || len(h.eventsOf(disklog.InDoubt)) != 1 {
			t.Fatalf("depth %d: events after a failed flush %+v", depth, h.events)
		}
		for i := range depth {
			chunk, lba := chunkOf(uint32(3+i)), core.LBA(18+4*i)
			if !bytes.Equal(h.read(lba, 1), blockData(chunk, uint64(4+i), 0)) {
				t.Fatalf("depth %d: reads do not see round %d's data at LBA %d", depth, 4+i, lba)
			}
		}
		unflushed := h.disk.Unflushed()
		if unflushed != 3*depth {
			t.Fatalf("depth %d: %d blocks unflushed", depth, unflushed)
		}
		for mask := range 1 << unflushed {
			h, _ := failedFlush(t, depth)
			h.disk.Crash(func(i int, _ core.LBA) bool { return mask>>i&1 == 1 })
			res := h.reopen()
			if res.durable < 3 || res.durable > uint64(3+depth) {
				t.Fatalf("depth %d, landed %b: recovered LSN %d", depth, mask, res.durable)
			}
			if mask == 1<<unflushed-1 && res.durable != uint64(3+depth) {
				t.Fatalf("depth %d: every block landed, recovered LSN %d", depth, res.durable)
			}
			h.wantLSNs(res, lsnRange(1, res.durable))
			for lsn := uint64(4); lsn <= res.durable; lsn++ {
				if round := mask >> (3 * (lsn - 4)) & 7; round != 7 {
					t.Fatalf("depth %d, landed %b: kept LSN %d with only blocks %b of it", depth, mask, lsn, round)
				}
			}
			if err := oracleCheck(res); err != nil {
				t.Fatalf("depth %d, landed %b: %v", depth, mask, err)
			}
			h.readBack(res.index)
		}
	}
}

// headerAt decodes the record header at lba as a record of this log at that place.
func (h *harness) headerAt(lba core.LBA) (disklog.RecordHeader, error) {
	seg, block := uint32(uint64(lba)/uint64(h.geo.SegmentBlocks)), uint32(uint64(lba)%uint64(h.geo.SegmentBlocks))
	left := h.geo.SegmentBlocks - block
	place := disklog.Place{LogID: h.logID, Seq: h.segmentSeq(seg), Offset: block}
	return disklog.DecodeHeader(h.read(lba, uint64(left)), place, left, nil)
}

// stepWrites executes every pending write and none of the flushes.
func (h *harness) stepWrites() {
	h.t.Helper()
	for i := 0; i < len(h.pending); {
		if h.pending[i].act.Kind == core.ActDiskWrite {
			h.step(i)
			continue
		}
		i++
	}
}

func TestRecoverEndsTheLogOnlyWhereNoLaterHeaderNamesItDurable(t *testing.T) {
	t.Parallel()
	const lsn4, lsn5 = core.LBA(74), core.LBA(77)
	inFlight := func(durable int) func(h *harness) {
		return func(h *harness) {
			h.twoBlockWrites(durable)
			for i := durable; i < 5; i++ {
				h.submit(disklog.Hot, h.chunkWrite(uint32(i), 0, 2, uint64(i+1)))
			}
			h.stepWrites()
		}
	}
	allDurable := func(h *harness) { h.twoBlockWrites(5) }
	cases := []struct {
		name         string
		depth, open  int
		write        func(h *harness)
		lose         func(h *harness)
		names        map[core.LBA]uint64
		unreadable   []core.LBA
		lsns         []uint64
		corrupt      uint64
		zeroedHeader []core.LBA
	}{
		{
			name: "depth 1, record 5 torn", depth: 1, open: 1, write: inFlight(4),
			lose:  func(h *harness) { h.crashLanding(77, 78) },
			names: map[core.LBA]uint64{lsn5: 4}, lsns: lsnRange(1, 4),
		},
		{
			name: "depth 1, record 4's header damaged", depth: 1, open: 1, write: allDurable,
			lose:  func(h *harness) { misplace(h, 74) },
			names: map[core.LBA]uint64{lsn5: 4}, corrupt: 4,
		},
		{
			name: "depth 1, record 3's header damaged", depth: 1, open: 1, write: allDurable,
			lose:  func(h *harness) { misplace(h, 71) },
			names: map[core.LBA]uint64{lsn4: 3, lsn5: 4}, corrupt: 3,
		},
		{
			name: "depth 2, round 5 begun after round 4 was durable, record 4's header damaged", depth: 2, open: 2, write: allDurable,
			lose:  func(h *harness) { misplace(h, 74) },
			names: map[core.LBA]uint64{lsn5: 4}, corrupt: 4,
		},
		{
			name: "depth 2, rounds 4 and 5 in flight, record 4 missing", depth: 2, open: 2, write: inFlight(3),
			lose:  func(h *harness) { h.crashLanding(77, 78, 79) },
			names: map[core.LBA]uint64{lsn5: 3}, lsns: lsnRange(1, 3), zeroedHeader: []core.LBA{lsn5},
		},
		{
			name: "depth 2, rounds 4 and 5 in flight, record 5 missing", depth: 2, open: 2, write: inFlight(3),
			lose:  func(h *harness) { h.crashLanding(74, 75, 76) },
			names: map[core.LBA]uint64{lsn4: 3}, lsns: lsnRange(1, 4),
		},
		{
			name: "written at depth 1, opened at depth 2, record 4's header damaged", depth: 1, open: 2, write: allDurable,
			lose:  func(h *harness) { misplace(h, 74) },
			names: map[core.LBA]uint64{lsn5: 4}, corrupt: 4,
		},
		{
			name: "depth 3, rounds 3, 4 and 5 in flight, record 3 torn", depth: 3, open: 3, write: inFlight(2),
			lose:  func(h *harness) { h.crashLanding(71, 72, 74, 75, 76, 77, 78, 79) },
			names: map[core.LBA]uint64{71: 2, lsn4: 2, lsn5: 2}, lsns: lsnRange(1, 2),
		},
		{
			name: "depth 2, rounds 4 and 5 in flight, record 4 damaged, record 5's prelude torn", depth: 2, open: 2, write: inFlight(3),
			lose: func(h *harness) {
				h.crashLanding(74, 75, 77, 78, 79)
				b := h.read(lsn5, 1)
				clear(b[40:])
				h.disk.Put(lsn5, b)
			},
			names: map[core.LBA]uint64{lsn4: 3}, unreadable: []core.LBA{lsn5}, lsns: lsnRange(1, 3),
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := testConfig(0)
			cfg.CommitDepth = c.depth
			h := formatted(t, gib, cfg)
			c.write(h)
			c.lose(h)
			for lba, want := range c.names {
				hdr, err := h.headerAt(lba)
				if err != nil || hdr.Record.Durable != want {
					t.Fatalf("header at LBA %d: %+v, %v; want it to name %d durable", lba, hdr.Record, err, want)
				}
			}
			for _, lba := range c.unreadable {
				if hdr, err := h.headerAt(lba); err == nil {
					t.Fatalf("header at LBA %d reads as LSN %d", lba, hdr.Record.LSN)
				}
			}
			h.cfg.CommitDepth = c.open
			if c.corrupt != 0 {
				wantCorrupt(t, h.recover(disklog.ModeOpen), c.corrupt)
				wantCorrupt(t, h.recover(disklog.ModeRebuild), c.corrupt)
				return
			}
			h.wantLSNs(h.reopen(), c.lsns)
			for _, lba := range c.zeroedHeader {
				if !isZeroBlock(h.read(lba, 1)) {
					t.Fatalf("header at LBA %d was not erased", lba)
				}
			}
			last := c.lsns[len(c.lsns)-1]
			h.put(disklog.Hot, h.chunkWrite(9, 0, 1, 9))
			d := h.eventsOf(disklog.Durable)
			if len(d) != 1 || h.view(d[0].LSN) != last+1 {
				t.Fatalf("next write after recovering LSN %d: %+v", last, d)
			}
			if got := h.record(d[0]).Record.Durable; got != last+1 {
				t.Fatalf("LSN %d names %d durable, want %d, the start's first record", d[0].LSN, got, last+1)
			}
		})
	}
}
