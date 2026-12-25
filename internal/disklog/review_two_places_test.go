package disklog_test

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// commit_depth 2. LSN 1 to 3 are acknowledged, 1 and 3 in the hot lane, 2 in the cold one, 2 and 3 having gone out together. The headers of
// LSN 1 and 3 fail their reads at one start, which calls LSN 1 lost and writes over both places, as either may have held it. The power goes
// with one of the two writes landed, and then every block reads well. The next start names LSN 3 in some way: it replays it, calls it lost
// or in doubt, calls the disk's word void by another loss, or refuses.
func TestReviewAWriteOverTwoPlacesCutShortDropsNoAcknowledgedWrite(t *testing.T) {
	for _, landed := range []int{0, 1} {
		cfg := testConfig(0)
		cfg.CommitDepth = 2
		h := slotHarness(t, 512, 8, cfg)
		h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
		h.submit(disklog.Cold, h.chunkWrite(2, 0, 1, 2))
		h.submit(disklog.Hot, h.chunkWrite(3, 0, 1, 3))
		h.run()
		at := map[uint64]core.LBA{}
		for _, ev := range h.eventsOf(disklog.Durable) {
			at[ev.LSN] = ev.LBA
		}
		h.crashLanding()
		heal := h.failReads(at[1], at[3])
		place, wrote := []core.LBA{at[1], at[3]}, 0
		_, crashed := h.recoverOnce(disklog.ModeOpen, func(a core.Action) bool {
			if a.Kind == core.ActDiskWrite && (a.LBA == at[1] || a.LBA == at[3]) {
				wrote++
			}
			if a.Kind != core.ActDiskFsync || a.Settle {
				return false
			}
			h.disk.Crash(func(_ int, lba core.LBA) bool { return lba == place[landed] })
			return true
		})
		heal()
		if !crashed {
			t.Fatal("the first start wrote nothing")
		}
		res := h.recover(disklog.ModeOpen)
		said := res.err != nil || slices.Contains(res.lsns(), 3) || len(res.lostRecords) > 0 ||
			slices.ContainsFunc(res.doubted, func(e disklog.Entry) bool { return e.Chunk == chunkOf(3) })
		if !said {
			t.Errorf("%d places written over, the write to LSN %d's landed: the next start opens with %v up to %d and no word of LSN 3", wrote, []int{1, 3}[landed], res.lsns(), res.durable)
		}
	}
}
