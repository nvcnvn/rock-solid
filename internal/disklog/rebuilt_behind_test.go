package disklog_test

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// leftover is the header of LSN 3 as it lay third in the hot lane, all of its first sector gone: of a round an earlier start dropped, which it did
// not see as the drive gave it other bytes, and after which the log gave LSN 3 out again.
func leftover(t *testing.T, cfg disklog.Config) (at core.LBA, block []byte) {
	h := slotHarness(t, 1024, 12, cfg)
	for i := uint32(1); i <= 3; i++ {
		h.put(disklog.Hot, h.chunkWrite(i, 0, 1, uint64(i)))
	}
	at = placesOf(h)[3]
	block = h.disk.Durable(at)
	clear(block[:512])
	return at, block
}

// The hot lane holds LSNs 1 and 4 and, behind them, the leftover of an LSN 3 given out again since; the cold lane holds the real LSNs 2 and 3. The
// leftover is no second LSN 3: every start replays the four and calls nothing lost.
func TestALeftoverOlderThanTheRecordBeforeItIsNoRecord(t *testing.T) {
	cfg := testConfig(0)
	at, block := leftover(t, cfg)
	h := slotHarness(t, 1024, 12, cfg)
	for i, s := range []disklog.Stream{disklog.Hot, disklog.Cold, disklog.Cold, disklog.Hot} {
		h.put(s, h.chunkWrite(uint32(i+1), 0, 1, uint64(i+1)))
	}
	h.crashLanding()
	h.disk.Put(at, block)
	for start := 1; start <= 2; start++ {
		if res := h.recover(disklog.ModeOpen); res.err != nil || !slices.Equal(res.lsns(), []uint64{1, 2, 3, 4}) || len(res.lostRecords) != 0 {
			t.Fatalf("start %d: %v; want LSNs 1 to 4", start, res)
		}
		h.crashLanding()
	}
}

// commit_depth 2. As above, but LSN 4 and, in the cold lane, LSN 5 went out together and are acknowledged, and a block of LSN 4 rotted. The start
// marks both in doubt, and the power goes with only the mark of LSN 4 landed. The leftover behind that mark was not written since it, so the mark
// still puts LSN 5 in doubt at the next start.
func TestALeftoverBehindAMarkLeavesTheMarksWord(t *testing.T) {
	cfg := testConfig(0)
	cfg.CommitDepth = 2
	at, block := leftover(t, cfg)
	h := slotHarness(t, 1024, 12, cfg)
	for i, s := range []disklog.Stream{disklog.Hot, disklog.Cold, disklog.Cold} {
		h.put(s, h.chunkWrite(uint32(i+1), 0, 1, uint64(i+1)))
	}
	h.submit(disklog.Hot, h.chunkWrite(4, 0, 1, 4))
	h.submit(disklog.Cold, h.chunkWrite(5, 0, 1, 5))
	h.run()
	four := placesOf(h)[4]
	h.crashLanding()
	h.disk.FlipBit(four+1, 7, 1)
	h.disk.Put(at, block)
	if _, cut := h.recoverOnce(disklog.ModeOpen, func(a core.Action) bool {
		if a.Kind != core.ActDiskFsync || a.Settle {
			return false
		}
		h.disk.Crash(func(_ int, l core.LBA) bool { return l == four })
		return true
	}); !cut {
		t.Fatal("the start flushed nothing")
	}
	for start := 1; start <= 2; start++ {
		res := h.recover(disklog.ModeOpen)
		for _, v := range []uint32{4, 5} {
			if res.err != nil || !slices.ContainsFunc(res.doubted, func(e disklog.Entry) bool { return e.Chunk == chunkOf(v) }) {
				t.Fatalf("start %d: %v; want LSNs 4 and 5 in doubt", start, res)
			}
		}
		h.crashLanding()
	}
}
