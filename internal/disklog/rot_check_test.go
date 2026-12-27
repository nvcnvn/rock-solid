package disklog_test

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// The last record, which no header vouches for, writes a whole chunk to a slot whose block then
// fails its read: the record ends the log, as one whose slot does not check does, and its slot
// write is in doubt. In a fresh slot segment (regression: seeds 127, 220 and 1263 of
// TestRotAmongFaultsOnSlotDisksIsRepairedOrTrulyLost) the segment's first block is chunk data,
// which reads as no segment header; the slot write of the dropped record names it a freed slot
// segment, which is not read in full. In a segment an earlier durable record's slot holds, the
// slot check is the only read that sees the block.
func TestAnUnreadableSlotBlockOfTheLastRecordIsInDoubt(t *testing.T) {
	for _, c := range []struct {
		name   string
		shared bool
	}{{"fresh slot segment", false}, {"segment a durable slot holds", true}} {
		t.Run(c.name, func(t *testing.T) {
			h := slotHarness(t, 4096, 8, testConfig(0))
			h.put(disklog.Hot, h.write(1, 1, 1))
			last, slot := uint64(2), uint16(0)
			if c.shared {
				h.put(disklog.Hot, h.whole(2, 2, chunkData(2, 2)))
				last, slot = 3, 1
			}
			h.put(disklog.Hot, h.whole(3, last, chunkData(3, last)))
			d := h.eventsOf(disklog.Durable)
			if len(d) == 0 || d[len(d)-1].LSN != last {
				t.Fatalf("durable events %+v, want the last at LSN %d", d, last)
			}
			bad := h.geo.SlotLBA(2, slot) + 500
			h.disk.StickyBad(bad, bad, sim.FailIO)
			h.crashLanding()
			res := h.recover(disklog.ModeOpen)
			if res.err != nil {
				t.Fatal(res.err)
			}
			h.wantLSNs(res, lsnRange(1, last-1))
			if len(res.doubted) != 1 || res.doubted[0].Kind != disklog.EntrySlot || res.doubted[0].Version != last {
				t.Fatalf("doubted %+v, want the dropped record's slot write at version %d", res.doubted, last)
			}
		})
	}
}

// At depth 2 records 4 and 5 are acknowledged from one batch of rounds in flight; record 5 names
// 3 durable. A chunk block of record 3, which record 4 names durable, that fails its read is rot
// and replays. One of record 4, which no header vouches for, ends the log before it, as a block
// failing its checksum does, and the writes of records 4 and 5 are in doubt (regression: seeds
// 207, 1007 and 1547 of TestRotAmongFaultsIsRepairedOrTrulyLost, 271 of its slot-disk run).
func TestAnUnreadableChunkBlockAtCommitDepth2(t *testing.T) {
	for _, c := range []struct {
		name string
		lsn  uint64
	}{{"vouched", 3}, {"in the window", 4}} {
		t.Run(c.name, func(t *testing.T) {
			cfg := testConfig(0)
			cfg.CommitDepth = 2
			h := formatted(t, gib, cfg)
			h.twoBlockWrites(3)
			h.submit(disklog.Hot, h.chunkWrite(3, 0, 2, 4))
			h.submit(disklog.Hot, h.chunkWrite(4, 0, 2, 5))
			h.run()
			if hdr, err := h.headerAt(77); err != nil || hdr.Record.LSN != 5 || hdr.Record.Durable != 3 {
				t.Fatalf("header at 77: %+v %v", hdr.Record, err)
			}
			var bad core.LBA
			for _, e := range h.eventsOf(disklog.Durable) {
				if e.LSN == c.lsn {
					bad = e.LBA + core.LBA(e.HeaderBlocks)
				}
			}
			h.disk.StickyBad(bad, bad, sim.FailIO)
			h.crashLanding()
			res := h.recover(disklog.ModeOpen)
			if c.lsn == 3 {
				if res.err != nil {
					t.Fatal(res.err)
				}
				h.wantLSNs(res, lsnRange(1, 5))
				return
			}
			if res.err != nil {
				t.Fatal(res.err)
			}
			h.wantLSNs(res, lsnRange(1, 3))
			var vs []uint64
			for _, e := range res.doubted {
				vs = append(vs, e.Version)
			}
			if !slices.Equal(vs, []uint64{4, 5}) {
				t.Fatalf("doubted versions %v, want [4 5]", vs)
			}
		})
	}
}

// Regression (seeds 14 and 1181 of TestRotAmongFaultsOnSlotDisksIsRepairedOrTrulyLost, crashes
// with bad blocks allowed): a slot segment's first two blocks are chunk data, read with the segment
// headers. One failing its read is a bad block of the slot, which a read of the chunk finds and
// repair rewrites, not a failed open; LSN 3 names the slot's record durable. Where the second fails the
// segment is named for the caller's index to prove a slot segment (SlotHeads), as recovery alone cannot tell it from one
// opened again for records (TestAReopenedSlotSegmentWithBothHeadBlocksUnreadableIsLeftToTheIndex,
// TestASlotSegmentOpenedAgainBehindABadBlockIsNotForgotten); with a torn record to erase as well, the caller is asked first:
// one that refuses leaves every byte, and past one that goes on the header is written over.
func TestAnUnreadableHeadBlockOfASlotSegmentOpens(t *testing.T) {
	for _, c := range []struct {
		first, last uint32
		torn        bool
	}{{0, 0, false}, {1, 1, false}, {0, 1, false}, {0, 0, true}, {0, 1, true}, {1, 1, true}} {
		t.Run(fmt.Sprintf("blocks %d to %d, torn %v", c.first, c.last, c.torn), func(t *testing.T) {
			h := slotHarness(t, 4096, 8, testConfig(0))
			h.put(disklog.Hot, h.write(1, 1, 1))
			h.put(disklog.Hot, h.whole(2, 2, chunkData(2, 2)))
			h.put(disklog.Hot, h.write(3, 1, 3))
			h.put(disklog.Hot, h.write(4, 1, 4))
			h.wantSlots(h.geo.SlotLBA(2, 0))
			var land []core.LBA
			if c.torn {
				h.submit(disklog.Hot, h.write(5, 1, 5))
				land = append(land, h.pending[0].act.LBA)
				h.step(0)
			}
			h.disk.StickyBad(h.geo.LBA(2, c.first), h.geo.LBA(2, c.last), sim.FailIO)
			h.crashLanding(land...)
			var torn []byte
			if c.torn {
				torn = bytes.Clone(h.read(land[0], 1))
				h.refuseLost = true
				res := h.recover(disklog.ModeOpen)
				if asked := c.last == 1; asked != (res.err != nil) || asked && !bytes.Equal(torn, h.read(land[0], 1)) {
					t.Fatalf("recovery: %v; want the caller asked only with a segment to prove, and nothing written once it refuses", res.err)
				}
				h.refuseLost = false
				h.crashLanding()
			}
			res := h.recover(disklog.ModeOpen)
			if res.err != nil {
				t.Fatal(res.err)
			}
			h.wantLSNs(res, lsnRange(1, 4))
			if c.torn && bytes.Equal(torn, h.read(land[0], 1)) {
				t.Fatal("the torn header is as it was: a later start may replay it")
			}
			if want := c.last == 1; want != slices.Equal(res.slotHeads, []uint32{2}) {
				t.Fatalf("slot heads %v", res.slotHeads)
			}
		})
	}
}

// Regression (seed 515 of TestRotAmongFaultsIsRepairedOrTrulyLost, 1047 and 1115 of its slot-disk
// run): a lane's records lie end to end, so a block past a free one that reads whole holds no
// record that was ever acknowledged, and failing its read past the tail opens the disk. At the
// tail's own block, where the next record's header would lie, it may hide the last acknowledged
// record and fails recovery, naming the block.
func TestAnUnreadableBlockPastTheTailOpens(t *testing.T) {
	for _, c := range []struct {
		name  string
		after core.LBA
		opens bool
	}{{"past a free block", 5, true}, {"at the tail", 0, false}} {
		t.Run(c.name, func(t *testing.T) {
			h := formatted(t, gib, testConfig(0))
			h.twoBlockWrites(3)
			d := h.eventsOf(disklog.Durable)
			last := d[len(d)-1]
			bad := last.LBA + core.LBA(last.HeaderBlocks) + 2 + c.after
			h.disk.StickyBad(bad, bad, sim.FailIO)
			h.crashLanding()
			res := h.recover(disklog.ModeOpen)
			if !c.opens {
				var ue *disklog.UnreadError
				if !errors.Is(res.err, core.DiskIO) || !errors.As(res.err, &ue) || ue.LBA != bad {
					t.Fatalf("recovery: %v, replayed %v; want Disk(Io) naming block %d", res.err, res.lsns(), bad)
				}
				return
			}
			if res.err != nil {
				t.Fatal(res.err)
			}
			h.wantLSNs(res, lsnRange(1, 3))
		})
	}
}

// A slot segment freed after the manifest and opened again for the cold lane's records 4 to 6, all
// acknowledged, whose blocks 0 and 1 then both fail their reads. Replay marks it the slot segment
// it was, and nothing in the log tells it from one: recovery ends the log at 3 only with the
// segment named for the caller, whose index, mapping no slot there, fails the open
// (chunkstore's TestBothHeadBlocksOfASlotSegmentFailing) rather than drop three acknowledged records unseen.
func TestAReopenedSlotSegmentWithBothHeadBlocksUnreadableIsLeftToTheIndex(t *testing.T) {
	h := slotHarness(t, 4096, 8, testConfig(0))
	h.submit(disklog.Hot, h.write(1, 1, 1))
	h.submit(disklog.Hot, h.whole(2, 1, chunkData(2, 1)))
	h.run()
	if err := h.log.FreeSlot(h.geo.SlotLBA(2, 0), &h.out); err != nil {
		t.Fatal(err)
	}
	h.absorb()
	h.submit(disklog.Hot, h.write(3, 1, 3))
	h.run()
	for i := range uint32(3) {
		h.submit(disklog.Cold, h.write(4+i, 1, uint64(4+i)))
		h.run()
	}
	if got := h.segmentHeader(2); got.Stream != disklog.Cold {
		t.Fatalf("segment 2 not opened for the cold records: %+v", got)
	}
	if d := h.eventsOf(disklog.Durable); len(d) == 0 || d[len(d)-1].LSN != 6 {
		t.Fatalf("durable events %+v, want the last at LSN 6", d)
	}
	h.disk.StickyBad(h.geo.LBA(2, 0), h.geo.LBA(2, 1), sim.FailIO)
	h.crashLanding()
	if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable != 3 || !slices.Equal(res.slotHeads, []uint32{2}) {
		t.Fatalf("recovery: %v, durable %d, slot heads %v; want LSN 3 with segment 2 named", res.err, res.durable, res.slotHeads)
	}
}

// The last record, acknowledged, writes a whole chunk to slot 0 of slot segment 2, freed and taken
// again while slot 1 stays in use, and block 1 of that slot then fails its read: the slot check
// finds it as it finds block 500, so the record ends the log with its write in doubt.
func TestAnUnreadableBlock1OfTheLastRecordsSlot0IsInDoubt(t *testing.T) {
	h := slotHarness(t, 4096, 8, testConfig(0))
	h.submit(disklog.Hot, h.write(9, 1, 9))
	h.submit(disklog.Hot, h.whole(1, 1, chunkData(1, 1)))
	h.run()
	h.submit(disklog.Hot, h.whole(1, 2, chunkData(1, 2)))
	h.run()
	h.wantSlots(h.geo.SlotLBA(2, 0), h.geo.SlotLBA(2, 1))
	if err := h.log.FreeSlot(h.geo.SlotLBA(2, 0), &h.out); err != nil {
		t.Fatal(err)
	}
	h.absorb()
	h.submit(disklog.Hot, h.write(8, 1, 8))
	h.run()
	h.submit(disklog.Hot, h.whole(3, 1, chunkData(3, 1)))
	h.run()
	d := h.eventsOf(disklog.Durable)
	last := d[len(d)-1]
	if e := last.Entries[0]; e.Segment != 2 || e.Slot != 0 {
		t.Fatalf("the last chunk went to slot %d of segment %d, want slot 0 of segment 2", e.Slot, e.Segment)
	}
	h.disk.StickyBad(h.geo.LBA(2, 1), h.geo.LBA(2, 1), sim.FailIO)
	h.crashLanding()
	wantInDoubt(t, h.recover(disklog.ModeOpen), last)
}

// wantInDoubt checks recovery opened before the last record and reports its slot write in doubt.
func wantInDoubt(t *testing.T, res *recovered, last disklog.Event) {
	t.Helper()
	if res.err != nil {
		t.Fatal(res.err)
	}
	if res.durable != last.LSN-1 || len(res.doubted) != 1 || res.doubted[0] != last.Entries[0] {
		t.Fatalf("recovered to LSN %d doubting %+v; want %d, doubting %+v", res.durable, res.doubted, last.LSN-1, last.Entries[0])
	}
}
