package disklog_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// The header of the last acknowledged record fails its read, or rots past its first sector, and a power cut lands the
// header of the round in flight behind it and not its data. A start reports the record lost and drops the round, and its
// header, marked in doubt, is all that proves the loss. The disk is then restarted before the log writes a round, or
// that start is cut once its mark is flushed: the next start says the same, and does not refuse the disk.
func TestALossOnlyAMarkProvesOpensAgainBeforeTheNextRound(t *testing.T) {
	for _, unread := range []bool{true, false} {
		for _, cut := range []bool{false, true} {
			t.Run(fmt.Sprintf("header unread %v, first start cut %v", unread, cut), func(t *testing.T) {
				h := slotHarness(t, 1024, 8, testConfig(0))
				for i := range uint32(3) {
					h.put(disklog.Hot, h.chunkWrite(i, 0, 200, uint64(i+1)))
				}
				last := h.lastHeader()
				h.submit(disklog.Hot, h.chunkWrite(9, 0, 1, 9))
				at := h.pending[slices.IndexFunc(h.pending, func(p pendingIO) bool { return p.act.Kind == core.ActDiskWrite })].act.LBA
				h.stepWrites()
				h.disk.Crash(func(_ int, lba core.LBA) bool { return lba == at })
				if unread {
					h.disk.StickyBad(last, last, sim.FailIO)
				} else {
					h.disk.FlipBit(last, 600, 1)
				}
				if cut {
					marked := false
					if _, crashed := h.recoverOnce(disklog.ModeOpen, func(a core.Action) bool {
						if marked && a.Kind == core.ActDiskFsync {
							h.disk.Crash(func(int, core.LBA) bool { return true })
							return true
						}
						marked = marked || a.Kind == core.ActDiskWrite
						return false
					}); !crashed {
						t.Fatal("the first start marked nothing")
					}
				}
				for start := 1; start <= 3; start++ {
					res := h.recover(disklog.ModeOpen)
					if res.err != nil || res.durable != 3 || !slices.Equal(lostLSNs(res), []uint64{3}) || !slices.Equal(res.lsns(), []uint64{1, 2}) {
						t.Fatalf("start %d: %v, replayed %v up to %d, lost %v; want LSNs 1 and 2, and 3 lost", start, res.err, res.lsns(), res.durable, lostLSNs(res))
					}
					if len(res.doubted) != 1 || res.doubted[0].Chunk != chunkOf(9) {
						t.Fatalf("start %d: %v in doubt, want the torn round's one write", start, res.doubted)
					}
					h.crashLanding()
				}
			})
		}
	}
}
