package disklog_test

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// Two rounds are in flight at commit_depth 2 when the power goes: nothing of the first lands, and of the second all but its header's
// first sector. The first is written again and acknowledged, the second again in flight when the power goes again, none of it landing: the
// log ends at the last acknowledged round, and the round dropped at the first start does not come back.
func TestReviewADroppedRoundLackingItsFirstSectorStaysDropped(t *testing.T) {
	data := chunkData(2, 1)
	for _, c := range []struct {
		name string
		item func(h *harness, idx uint32) disklog.Item
	}{
		{"one header block", func(h *harness, idx uint32) disklog.Item { return h.write(idx, 120, 1) }},
		{"two header blocks", func(h *harness, idx uint32) disklog.Item { return h.whole(idx, 1, data) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := testConfig(128)
			cfg.CommitDepth = 2
			h := slotHarness(t, 4096, 8, cfg)
			h.put(disklog.Hot, c.item(h, 2))
			h.submit(disklog.Hot, c.item(h, 3))
			h.submit(disklog.Hot, c.item(h, 4))
			var recs []core.LBA
			for i := len(h.pending) - 1; i >= 0; i-- {
				if a := h.pending[i].act; a.Kind == core.ActDiskWrite {
					if !isSlotWrite(a) {
						recs = append(recs, a.LBA)
					}
					h.step(i)
				}
			}
			slices.Sort(recs)
			if len(recs) != 2 {
				t.Fatalf("records in flight at %v", recs)
			}
			first, second := recs[0], recs[1]
			h.disk.CrashSectors(func(_ int, lba core.LBA, s int) bool {
				return lba != second && (lba < first || lba >= second) || lba == second && s != 0
			})
			res := h.reopen()
			t.Logf("first start: durable %d, lost %v, %d in doubt, %d erased; block of the dropped header zero: %v", res.durable, lostLSNs(res), len(res.doubted), res.erased, isZeroBlock(h.read(second, 1)))
			if res.durable != 1 {
				t.Fatalf("opened at LSN %d, want 1", res.durable)
			}
			h.put(disklog.Hot, c.item(h, 3))
			acked := h.log.DurableLSN()
			at := h.cutRound(c.item(h, 5), func(core.LBA, int) bool { return false })
			if at != second {
				t.Fatalf("the round went to %d, not %d", at, second)
			}
			res = h.recover(disklog.ModeOpen)
			var got []disklog.Entry
			for _, ev := range res.replayed {
				got = append(got, ev.Entries...)
			}
			if res.err != nil || res.durable != acked {
				t.Fatalf("recovered to LSN %d, %v, acknowledged %d; the dropped write of chunk 4 is replayed: %v", res.durable, res.err, acked,
					slices.ContainsFunc(got, func(e disklog.Entry) bool { return e.Chunk == chunkOf(4) }))
			}
		})
	}
}

// A mark in doubt goes out and the power is cut with all of it landed but its parity sector; the next start is not cut. Then the
// mark's first sector rots: the record it dropped does not come back.
func TestReviewAMarkWhoseParityNeverLandedStaysAMark(t *testing.T) {
	r := core.NewRand(2)
	for _, n := range []int{20, 120} {
		h := slotHarness(t, 1024, 8, testConfig(0))
		h.twoBlockWrites(4)
		last := h.manyInARound(n)
		h.disk.FlipBit(last.LBA+core.LBA(last.HeaderBlocks), 100, 1)
		h.crashLanding()
		bad := last.LBA + core.LBA(last.HeaderBlocks)
		saved := h.read(last.LBA, uint64(last.HeaderBlocks))
		cut := false
		res := h.recoverCrashing(disklog.ModeOpen, func(a core.Action) bool {
			if cut || a.Kind != core.ActDiskFsync || bytes.Equal(h.read(last.LBA, 1), saved[:core.BlockSize]) {
				return false
			}
			cut = true
			h.disk.CrashSectors(func(_ int, lba core.LBA, s int) bool {
				return lba != last.LBA+core.LBA(last.HeaderBlocks-1) || s != 7
			})
			return true
		})
		if !cut {
			t.Fatal("no mark was cut")
		}
		h.disk.Flush()
		t.Logf("%d header blocks: the start after: durable %d, %d in doubt", last.HeaderBlocks, res.durable, len(res.doubted))
		if res.durable != last.LSN-1 || len(res.doubted) != n {
			t.Fatalf("setup")
		}
		h.damageSector(r, last.LBA, 0, sectorDamage["zeros"])
		h.disk.FlipBit(bad, 100, 1) // the data block's one bad read is over, as a transient misread would be
		if res = h.recover(disklog.ModeOpen); res.err != nil || res.durable != last.LSN-1 || len(res.doubted) != n {
			t.Errorf("%d header blocks: after the mark rots: %v, durable %d, %d in doubt; want %d and %d", last.HeaderBlocks, res.err, res.durable, len(res.doubted), last.LSN-1, n)
		}
	}
}

// A segment is opened again; the power is cut with its new header landed but for the last sector, which still holds an earlier use's
// header, and the round behind it whole. Rounds go on there and are acknowledged. Then the header's first sector rots.
func TestReviewAStaleCopyOfASegmentHeaderHidesNoRound(t *testing.T) {
	r := core.NewRand(3)
	for name, damage := range sectorDamage {
		h := slotHarness(t, 1024, 8, testConfig(0))
		h.twoBlockWrites(1)
		old, err := disklog.AppendSegmentHeader(nil, disklog.SegmentHeader{LogID: h.logID, Seq: 0, Index: 2, Stream: disklog.Cold})
		if err != nil {
			t.Fatal(err)
		}
		h.disk.Put(h.geo.LBA(2, 0), old)
		h.submit(disklog.Cold, h.write(7, 1, 7))
		h.stepWrites()
		at := h.geo.LBA(2, 0)
		h.disk.CrashSectors(func(_ int, lba core.LBA, s int) bool { return lba != at || s != 7 })
		res := h.reopen()
		if res.err != nil || res.durable != 2 {
			t.Fatalf("setup: %v, durable %d", res.err, res.durable)
		}
		h.put(disklog.Cold, h.write(8, 1, 8))
		acked := h.log.DurableLSN()
		h.crashLanding()
		h.damageSector(r, at, 0, damage)
		if res = h.recover(disklog.ModeOpen); res.err == nil && (res.durable != acked || res.lost != 0) {
			t.Errorf("%s: opened at LSN %d of %d acknowledged, lost %v, %d in doubt, headerless %d", name, res.durable, acked, lostLSNs(res), len(res.doubted), res.headerless)
		} else {
			t.Logf("%s: %v durable %d", name, res.err, res.durable)
		}
	}
}

// One sector of a segment's header rots, a start sets it right, and a later start finds the other one rotted.
func TestReviewASegmentHeaderSetRightIsWrittenBack(t *testing.T) {
	h := slotHarness(t, 1024, 8, testConfig(0))
	h.twoBlockWrites(1)
	h.put(disklog.Cold, h.write(7, 1, 7))
	h.crashLanding()
	at := h.geo.LBA(2, 0)
	sound := h.read(at, 1)
	h.damageSector(core.NewRand(1), at, 0, sectorDamage["zeros"])
	if res := h.reopen(); res.durable != 2 {
		t.Fatal(res.durable)
	}
	h.disk.Flush()
	if !bytes.Equal(h.read(at, 1), sound) {
		t.Errorf("the header's first sector is not written back")
	}
	_ = sim.SectorSize
}
