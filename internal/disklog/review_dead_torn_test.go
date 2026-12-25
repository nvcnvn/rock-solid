package disklog_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// The newest acknowledged record's header is longer than a block, a chunk slot's, and its LSN rotted, its parity too. A start calls it lost
// and writes over its first block. The power goes with some sectors of that one block landed, each whole or not at all. Every later start
// calls it lost too: it is proven by its own first sector alone, and the write it held was acknowledged.
func TestReviewATornWriteOverALostRecordLeavesItLost(t *testing.T) {
	for landed := range 1 << 8 {
		h := slotHarness(t, 2048, 12, testConfig(0))
		h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
		h.put(disklog.Hot, h.whole(2, 2, chunkData(2, 2)))
		at := h.eventsOf(disklog.Durable)[1].LBA
		h.crashLanding()
		disklogtest.RotHeader(h.disk, at, lsnByte+1, 0xa8)
		_, crashed := h.recoverOnce(disklog.ModeOpen, func(a core.Action) bool {
			if a.Kind != core.ActDiskFsync || a.Settle {
				return false
			}
			h.disk.CrashSectors(func(_ int, lba core.LBA, s int) bool { return lba == at && landed>>s&1 != 0 })
			return true
		})
		if !crashed {
			t.Fatal("the first start wrote nothing")
		}
		if res := h.recover(disklog.ModeOpen); res.err != nil || !slices.Equal(lostLSNs(res), []uint64{2}) {
			t.Errorf("sectors %08b of the write over it landed: %v, replayed %v, lost %v, %d in doubt; want LSN 2 lost", landed, res.err, res.lsns(), lostLSNs(res), len(res.doubted))
			if landed > 1 {
				return
			}
		}
	}
}

// commit_depth 4. LSN 1 is a Raft round in one lane with a rotted block, LSN 2 a write in the other lane whose header does not read. LSN 3
// or 4, whole behind them, proves both durable. Each has a place of its own that hides it, so the log opens and calls both lost.
func TestReviewALostRaftRoundLeavesTheOtherLanesHoleToTheRecordItHid(t *testing.T) {
	for _, first := range []disklog.Stream{disklog.Hot, disklog.Cold} {
		for _, third := range []disklog.Stream{disklog.Hot, disklog.Cold} {
			for _, before := range []int{0, 1, 3} {
				t.Run(fmt.Sprintf("lanes %d %d, %d rounds before", first, third, before), func(t *testing.T) {
					cfg := testConfig(0)
					cfg.CommitDepth = 4
					h := slotHarness(t, 512, 8, cfg)
					for i := range before {
						h.put(first, h.chunkWrite(uint32(10+i), 0, 1, 1))
					}
					h.put(first, h.blob(disklog.BlobRaftEntries, 9, 600, 1))
					h.put(disklog.Hot+disklog.Cold-first, h.chunkWrite(2, 0, 1, 2))
					h.put(third, h.chunkWrite(3, 0, 1, 3))
					evs := h.eventsOf(disklog.Durable)[before:]
					h.crashLanding()
					h.disk.FlipBit(evs[0].LBA+1, 7, 1)
					h.disk.StickyBad(evs[1].LBA, evs[1].LBA, sim.FailIO)
					want := []uint64{evs[0].LSN, evs[1].LSN}
					if res := h.recover(disklog.ModeOpen); res.err != nil || !slices.Equal(lostLSNs(res), want) {
						t.Fatalf("%v, replayed %v, lost %v; want %v lost", res.err, res.lsns(), lostLSNs(res), want)
					}
				})
			}
		}
	}
}
