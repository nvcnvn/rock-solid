package disklog_test

import (
	"errors"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A block of LSN 3, a Raft round, rots, and the header of LSN 5, the last write acknowledged, fails its read. LSN 4 proves
// LSN 3 lost, which says nothing of LSN 5: the start is refused, as it is with a sound LSN 3.
func TestAnUnreadableLastHeaderBehindALostRaftRoundFailsTheStart(t *testing.T) {
	h := slotHarness(t, 1024, 8, testConfig(0))
	for i := range uint32(2) {
		h.put(disklog.Hot, h.chunkWrite(i, 0, 1, uint64(i+1)))
	}
	h.put(disklog.Hot, h.blob(disklog.BlobRaftEntries, 9, 600, 4))
	three := h.lastHeader()
	h.put(disklog.Hot, h.chunkWrite(8, 0, 1, 8))
	h.put(disklog.Hot, h.chunkWrite(9, 0, 1, 9))
	five := h.lastHeader()
	h.crashLanding()
	h.disk.FlipBit(three+1, 7, 1)
	h.disk.StickyBad(five, five, sim.FailIO)
	var unread *disklog.UnreadError
	if res := h.recover(disklog.ModeOpen); !errors.As(res.err, &unread) || unread.LBA != five {
		t.Fatalf("%v, replayed %v up to %d, lost %v, doubted %v; want the start refused over block %d", res.err, res.lsns(), res.durable, lostLSNs(res), res.doubted, five)
	}
}
