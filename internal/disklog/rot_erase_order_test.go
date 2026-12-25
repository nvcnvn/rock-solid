package disklog_test

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// At commit_depth 2, LSN 4, a Raft round, and LSN 5, a chunk write, go out together and are both acknowledged. A block of
// LSN 4's data rots, so a start drops both: it erases LSN 4's header, which puts LSN 5 in doubt at every start, and marks
// LSN 5's. The power goes at any of its writes and flushes, any of what it had written landing: the next start still has
// LSN 5's write in doubt.
func TestAnAcknowledgedWriteBehindARottedRaftRoundStaysInDoubtOverACut(t *testing.T) {
	subsets := 1
	for stop, crashed := 1, true; crashed; stop++ {
		for sub := 0; sub < subsets && crashed; sub++ {
			cfg := testConfig(0)
			cfg.CommitDepth = 2
			h := slotHarness(t, 1024, 8, cfg)
			for i := range uint32(3) {
				h.put(disklog.Hot, h.chunkWrite(i, 0, 1, uint64(i+1)))
			}
			h.submit(disklog.Hot, h.blob(disklog.BlobRaftEntries, 9, 600, 4))
			four := h.pending[slices.IndexFunc(h.pending, func(p pendingIO) bool { return p.act.Kind == core.ActDiskWrite })].act.LBA
			h.submit(disklog.Hot, h.chunkWrite(9, 0, 1, 9))
			h.run()
			if got := h.log.DurableLSN(); got != 5 {
				t.Fatalf("durable up to %d, want both rounds acknowledged", got)
			}
			h.crashLanding()
			h.disk.FlipBit(four+1, 7, 1)
			n := 0
			_, crashed = h.recoverOnce(disklog.ModeOpen, func(a core.Action) bool {
				if a.Kind != core.ActDiskWrite && a.Kind != core.ActDiskFsync || a.Settle {
					return false
				}
				if n++; n < stop {
					return false
				}
				subsets = 1 << h.disk.Unflushed()
				h.disk.Crash(func(i int, _ core.LBA) bool { return sub>>i&1 != 0 })
				return true
			})
			if !crashed && stop < 3 {
				t.Fatalf("the start wrote or flushed %d times, want a mark and an erasure", stop-1)
			}
			res := h.recover(disklog.ModeOpen)
			doubted := slices.ContainsFunc(res.doubted, func(e disklog.Entry) bool { return e.Chunk == chunkOf(9) })
			if res.err != nil || !doubted && !slices.Contains(res.lsns(), 5) {
				t.Fatalf("cut at write or flush %d, landing %b: %v, replayed %v up to %d, lost %v, doubted %v: LSN 5's acknowledged write is gone without a word",
					stop, sub, res.err, res.lsns(), res.durable, lostLSNs(res), res.doubted)
			}
		}
	}
}
