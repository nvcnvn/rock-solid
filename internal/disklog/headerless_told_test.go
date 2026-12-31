package disklog_test

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// The header of the segment that the newest acknowledged write opened is damaged, so that no start can tell the write from a round in flight. The power
// fails once or twice at any write of a start, before anyone is told of it. The start that opens the disk then has the write, or says that it dropped a round.
func TestAStartCutShortDoesNotWriteOverWhatItHadToTell(t *testing.T) {
	t.Parallel()
	for cuts, more := 0, true; more; cuts++ {
		for _, lands := range []bool{true, false} {
			h := slotHarness(t, core.BlocksPerChunk, 24, testConfig(0))
			h.byLog = true
			h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
			h.crashLanding()
			h.disk.Put(h.geo.LBA(h.laneOpen("hot"), 0), make([]byte, core.BlockSize))
			more = false
			for range 2 {
				left := cuts
				var res *recovered
				var cut bool
				res, cut = h.recoverOnce(disklog.ModeOpen, func(a core.Action) bool {
					if a.Kind == core.ActDiskRead {
						return false
					}
					left--
					return left < 0
				})
				if !cut {
					if res.err == nil && !res.holds(1) && res.headerless == 0 && len(res.lostRecords) == 0 {
						t.Errorf("cut %d, landing %v: an acknowledged write is gone with no word: %v", cuts, lands, res)
					}
					break
				}
				more = true
				h.disk.CrashSectors(func(int, core.LBA, int) bool { return lands })
			}
			if more {
				if res := h.recover(disklog.ModeOpen); res.err == nil && !res.holds(1) && res.headerless == 0 && len(res.lostRecords) == 0 {
					t.Errorf("cut %d, landing %v: an acknowledged write is gone with no word: %v", cuts, lands, res)
				}
			}
		}
	}
}

// Once the log is open its owner was told, and the segment of the dropped round is one like any other free: the next round that opens a segment takes it.
func TestTheSegmentOfADroppedRoundIsUsedOnceTheLogIsOpen(t *testing.T) {
	h := slotHarness(t, core.BlocksPerChunk, 24, testConfig(0))
	h.byLog = true
	h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
	seg := h.laneOpen("hot")
	h.crashLanding()
	h.disk.Put(h.geo.LBA(seg, 0), make([]byte, core.BlockSize))
	if res := h.reopen(); res.headerless == 0 || h.laneOpen("hot") == seg {
		t.Fatalf("setup: headerless LSN %d, the start's own record in segment %d", res.headerless, h.laneOpen("hot"))
	}
	h.put(disklog.Cold, h.chunkWrite(2, 0, 1, 1))
	if got := h.laneOpen("cold"); got != seg {
		t.Errorf("the cold lane opened segment %d, want %d, free again", got, seg)
	}
}
