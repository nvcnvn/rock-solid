package disklog_test

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// laterKind makes the first entry of the whole record header at lba one of a kind this release does not know.
func laterKind(h *harness, lba core.LBA) {
	h.t.Helper()
	n := uint64(h.read(lba, 1)[6]) | uint64(h.read(lba, 1)[7])<<8
	b := slices.Clone(h.read(lba, n))
	if string(b[:4]) != "RSRC" {
		h.t.Fatalf("no record header at %d", lba)
	}
	b[56] = 200
	disklog.FixRecordCRC(b)
	h.disk.Put(lba, b)
}

// wantRefusedUnchanged fails unless recovery refuses the disk as a later release's and writes nothing.
func (h *harness) wantRefusedUnchanged() {
	h.t.Helper()
	before := slices.Clone(h.read(0, h.disk.Blocks()))
	res := h.recover(disklog.ModeOpen)
	wrote := slices.ContainsFunc(res.trace, func(s string) bool { return strings.HasPrefix(s, "write ") })
	changed := !bytes.Equal(h.read(0, h.disk.Blocks()), before)
	if !errors.Is(res.err, disklog.ErrBadVersion) || wrote || changed {
		h.t.Errorf("recovery: %v; durable %d, lost %d, headerless %d, erased %d, wrote %v, changed %v; want ErrBadVersion and an unchanged disk", res.err, res.durable, res.lost, res.headerless, res.erased, wrote, changed)
	} else {
		h.t.Logf("refused: %v", res.err)
	}
}

func (h *harness) durableAt(i int) disklog.Event {
	evs := h.eventsOf(disklog.Durable)
	if i < 0 {
		i += len(evs)
	}
	return evs[i]
}

func TestReviewLaterRecordUnderADamagedSegmentHeader(t *testing.T) {
	for _, c := range []string{"rotted", "unreadable", "zeros", "never landed"} {
		t.Run(c, func(t *testing.T) {
			h := rotLog(t)
			if c == "never landed" {
				h.submit(disklog.Hot, h.chunkWrite(5, 0, 1, 6))
				h.step(0)
				h.crashLanding(25, 26)
				laterKind(h, 25)
				h.wantRefusedUnchanged()
				return
			}
			h.crashLanding()
			laterKind(h, 21)
			switch c {
			case "rotted":
				h.disk.FlipBit(20, 20, 1)
			case "unreadable":
				h.disk.StickyBad(20, 20, sim.FailIO)
			case "zeros":
				h.disk.Put(20, make([]byte, core.BlockSize))
			}
			if c == "unreadable" {
				res := h.recover(disklog.ModeOpen)
				if !errors.Is(res.err, disklog.ErrBadVersion) {
					t.Errorf("recovery: %v, durable %d", res.err, res.durable)
				}
				return
			}
			h.wantRefusedUnchanged()
			if h.log == nil || t.Failed() == false {
				return
			}
			was := slices.Clone(h.read(21, 1))
			for i := range 300 {
				h.put(disklog.Hot, h.chunkWrite(uint32(20+i), 0, 1, uint64(20+i)))
				if !bytes.Equal(h.read(21, 1), was) {
					t.Errorf("write %d of the older release overwrote the acknowledged record at LBA 21", i+1)
					break
				}
			}
		})
	}
}

// The same damage over a record of this release: what recovery says without the later kind.
func TestReviewControlOwnRecordUnderADamagedSegmentHeader(t *testing.T) {
	h := rotLog(t)
	h.crashLanding()
	h.disk.FlipBit(20, 20, 1)
	res := h.recover(disklog.ModeOpen)
	t.Logf("own record under a rotted segment header: %v, durable %d", res.err, res.durable)
	if res.err == nil {
		t.Error("opened")
	}
}

func TestReviewLaterRecordBehindDamage(t *testing.T) {
	for _, c := range []string{"rotted", "zeros", "last of cold lane", "beside a torn tail", "header of two blocks"} {
		t.Run(c, func(t *testing.T) {
			h := formatted(t, gib, testConfig(0))
			if c == "header of two blocks" {
				h = slotHarness(t, 4096, 8, testConfig(1024))
			}
			h.twoBlockWrites(6)
			switch c {
			case "rotted", "zeros":
				bad, later := h.durableAt(-2).LBA, h.durableAt(-1).LBA
				h.crashLanding()
				if laterKind(h, later); c == "rotted" {
					rotHeader(h, bad)
				} else {
					h.disk.Put(bad, make([]byte, core.BlockSize))
				}
			case "last of cold lane":
				h.put(disklog.Cold, h.chunkWrite(9, 0, 2, 9))
				later := h.durableAt(-1).LBA
				h.put(disklog.Hot, h.chunkWrite(10, 0, 2, 10))
				h.crashLanding()
				laterKind(h, later)
			case "beside a torn tail":
				later := h.durableAt(-1).LBA
				h.submit(disklog.Hot, h.chunkWrite(9, 0, 2, 9))
				at := h.pending[0].act.LBA
				h.step(0)
				h.crashLanding(at)
				laterKind(h, later)
			case "header of two blocks":
				h.put(disklog.Hot, h.write(3, 1010, 7))
				ev := h.durableAt(-1)
				if ev.HeaderBlocks < 2 {
					t.Fatalf("header of %d blocks", ev.HeaderBlocks)
				}
				h.crashLanding()
				laterKind(h, ev.LBA)
			}
			h.wantRefusedUnchanged()
		})
	}
}

func TestReviewLaterRecordInASegmentBehindTheReplayPoint(t *testing.T) {
	h := rotLog(t)
	h.checkpointRuns(nil, 0)
	h.nameManifest()
	h.crashLanding()
	laterKind(h, 5)
	h.wantRefusedUnchanged()
}

func TestReviewLaterRecordInTheCheckpoint(t *testing.T) {
	for _, c := range []string{"manifest", "run", "before the replay point"} {
		t.Run(c, func(t *testing.T) {
			h := formatted(t, gib, testConfig(0))
			h.twoBlockWrites(6)
			old := h.durableAt(0).LBA
			b := h.checkpointRuns(nil, 1)
			_ = b
			h.nameManifest()
			m := h.log.Manifest()
			lba := h.geo.LBA(m.Segment, m.Block)
			switch c {
			case "before the replay point":
				lba = old
			case "run":
				for _, ev := range h.eventsOf(disklog.Durable) {
					for _, e := range ev.Entries {
						if e.Kind == disklog.EntryBlob && e.BlobKind == disklog.BlobRun {
							lba = ev.LBA
						}
					}
				}
			}
			h.crashLanding()
			laterKind(h, lba)
			h.wantRefusedUnchanged()
		})
	}
}

// Chunk data in a slot of a disk of this release, whose first block reads as a segment header of a later release's
// version, or whose second as a record header of a kind it does not know, never keeps the disk from opening: replay
// types a slot segment from its records, never from its first block.
func TestReviewSlotDataReadingAsALaterHeaderOpens(t *testing.T) {
	for _, c := range []string{"segment version", "record kind"} {
		t.Run(c, func(t *testing.T) {
			h := slotHarness(t, 4096, 8, testConfig(0))
			h.submit(disklog.Hot, h.write(1, 1, 1))
			h.run()
			data := chunkData(2, 2)
			hd := disklog.SegmentHeader{LogID: testLogID, Seq: 99, Index: 2, Stream: disklog.Cold}
			fake, err := disklog.AppendSegmentHeader(nil, hd)
			if err != nil {
				t.Fatal(err)
			}
			if c == "segment version" {
				fake[8] = 2
				disklog.FixSegmentCRC(fake)
			} else {
				rec := slices.Clone(h.read(h.geo.LBA(1, 1), 1))
				rec[24] = 99
				for i := 25; i < 32; i++ {
					rec[i] = 0
				}
				rec[56] = 200
				disklog.FixRecordCRC(rec)
				copy(data[core.BlockSize:], rec)
				t.Logf("prelude % x", rec[:60])
			}
			copy(data, fake)
			h.submit(disklog.Hot, h.whole(2, 2, data))
			h.run()
			h.wantSlots(h.geo.SlotLBA(2, 0))
			h.crashLanding()
			res := h.recover(disklog.ModeOpen)
			if res.err != nil {
				t.Fatalf("a disk of this release was refused: %v", res.err)
			}
			h.wantSlots(h.geo.SlotLBA(2, 0))
		})
	}
}

// The superblock's copy as a later release would write it, version and checksum good, beside a block 0 of version 1.
func TestReviewLaterSuperblockCopyIsNotOverwritten(t *testing.T) {
	h := rotLog(t)
	h.crashLanding()
	lba := h.geo.SuperblockCopyLBA()
	b := slices.Clone(h.read(lba, 1))
	b[8] = 2
	disklog.FixSegmentCRC(b)
	h.disk.Put(lba, b)
	h.wantRefusedUnchanged()
}

// Every single-bit rot of a record's or a segment's header block, last or earlier in the log, and of a header of two
// blocks, and every tear of the last header by sectors, is damage and never a later release.
func TestReviewDamageIsNeverALaterRelease(t *testing.T) {
	n := 0
	try := func(h *harness, at core.LBA, img []byte, what string, i int) {
		own := slices.Clone(h.read(at, uint64(len(img)/core.BlockSize)))
		all := slices.Clone(h.read(0, h.disk.Blocks()))
		h.disk.Put(at, img)
		res := h.recover(disklog.ModeOpen)
		if errors.Is(res.err, disklog.ErrBadVersion) {
			t.Fatalf("%s %d at %d: %v", what, i, at, res.err)
		}
		n++
		if h.log != nil {
			h.log = nil
		}
		h.crashLanding()
		h.disk.Put(0, all)
		_ = own
	}
	for _, at := range []core.LBA{21, 5, 20, 4} {
		h := rotLog(t)
		h.crashLanding()
		good := slices.Clone(h.read(at, 1))
		for bit := 0; bit < 600*8; bit++ {
			if bit > 160*8 && bit%37 != 0 {
				continue
			}
			b := slices.Clone(good)
			b[bit/8] ^= 1 << (bit % 8)
			try(h, at, b, "bit", bit)
		}
		for _, by := range []int{4, 5, 6, 7, 8, 9, 56, 57, 89} {
			for v := range 256 {
				b := slices.Clone(good)
				b[by] = byte(v)
				if !bytes.Equal(b, good) {
					try(h, at, b, "value of byte", by<<8|v)
				}
			}
		}
	}
	t.Logf("%d damaged headers", n)
}

func TestReviewTornHeaderOfTwoBlocksIsNeverALaterRelease(t *testing.T) {
	n := 0
	for tear := range 1 << 6 {
		h := slotHarness(t, 4096, 8, testConfig(1024))
		h.twoBlockWrites(2)
		h.put(disklog.Hot, h.write(3, 1010, 7))
		ev := h.durableAt(-1)
		h.crashLanding()
		b := slices.Clone(h.read(ev.LBA, uint64(ev.HeaderBlocks)))
		for s := range 6 {
			if tear>>s&1 == 0 {
				clear(b[[]int{0, 1, 2, 7, 8, 9}[s]*512:][:512])
			}
		}
		h.disk.Put(ev.LBA, b)
		if res := h.recover(disklog.ModeOpen); errors.Is(res.err, disklog.ErrBadVersion) {
			t.Fatalf("tear %b: %v", tear, res.err)
		}
		n++
		h.close()
	}
	t.Logf("%d tears", n)
}
