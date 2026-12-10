package disklog_test

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// The last record writes a slot in a segment an earlier durable record's slot already holds,
// so the scan after replay skips that segment and does not read the slot again: the slot block
// that fails its read in checkSlots is the only read that sees it, and recovery fails on it
// rather than end the log before an acknowledged record.
func TestAnUnreadableSlotBlockInASlotSegmentFailsRecovery(t *testing.T) {
	h := slotHarness(t, 4096, 8, testConfig(0))
	h.put(disklog.Hot, h.write(1, 1, 1))
	h.put(disklog.Hot, h.whole(2, 2, chunkData(2, 2)))
	h.put(disklog.Hot, h.whole(3, 3, chunkData(3, 3)))
	h.wantSlots(h.geo.SlotLBA(2, 0), h.geo.SlotLBA(2, 1))
	d := h.eventsOf(disklog.Durable)
	if len(d) == 0 || d[len(d)-1].LSN != 3 {
		t.Fatalf("durable events %+v, want the last at LSN 3", d)
	}
	bad := h.geo.SlotLBA(2, 1) + 500
	h.disk.StickyBad(bad, bad, sim.FailIO)
	h.crashLanding()
	res := h.recover(disklog.ModeOpen)
	if res.err == nil && res.durable < 3 {
		t.Fatalf("recovery ended the log at LSN %d with no error; LSN 3 was acknowledged", res.durable)
	}
	if res.err != nil && !errors.Is(res.err, core.DiskIO) {
		t.Fatalf("recovery: %v, want Disk(Io)", res.err)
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
// headers. One or both failing their read is a bad block of the slot, which a read of the chunk
// finds and repair rewrites, not a failed open; LSN 3 names the slot's record durable.
func TestAnUnreadableHeadBlockOfASlotSegmentOpens(t *testing.T) {
	for _, c := range []struct{ first, last uint32 }{{0, 0}, {1, 1}, {0, 1}} {
		t.Run(fmt.Sprintf("blocks %d to %d", c.first, c.last), func(t *testing.T) {
			h := slotHarness(t, 4096, 8, testConfig(0))
			h.put(disklog.Hot, h.write(1, 1, 1))
			h.put(disklog.Hot, h.whole(2, 2, chunkData(2, 2)))
			h.put(disklog.Hot, h.write(3, 1, 3))
			h.put(disklog.Hot, h.write(4, 1, 4))
			h.wantSlots(h.geo.SlotLBA(2, 0))
			h.disk.StickyBad(h.geo.LBA(2, c.first), h.geo.LBA(2, c.last), sim.FailIO)
			h.crashLanding()
			res := h.recover(disklog.ModeOpen)
			if res.err != nil {
				t.Fatal(res.err)
			}
			h.wantLSNs(res, lsnRange(1, 4))
		})
	}
}

// Regression (seed 515 of TestRotAmongFaultsIsRepairedOrTrulyLost, 1047 and 1115 of its slot-disk
// run): a lane's records lie end to end, so a block past a free one that reads whole holds no
// record that was ever acknowledged, and failing its read past the tail opens the disk. At the
// tail's own block, where the next record's header would lie, it may hide the last acknowledged
// record and fails recovery.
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
				if !errors.Is(res.err, core.DiskIO) {
					t.Fatalf("recovery: %v, replayed %v; want Disk(Io)", res.err, res.lsns())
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
