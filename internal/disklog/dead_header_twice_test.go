package disklog_test

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// commit_depth 1. A start lost LSN 1 and left its dead header. At a later start the header of LSN 2, right behind, reads as zeros. The one dead header
// stands for one record, not for both, so that start refuses the disk, or what it opens without stays gone.
func TestADeadHeaderStandsForOneLostRecord(t *testing.T) {
	h := slotHarness(t, 1024, 12, testConfig(0))
	for i := uint32(1); i <= 4; i++ {
		h.put(disklog.Hot, h.chunkWrite(i, 0, 1, uint64(i)))
	}
	at := placesOf(h)
	h.crashLanding()
	heal := h.failReads(at[1])
	if res := h.recover(disklog.ModeOpen); res.err != nil || !slices.Equal(lostLSNs(res), []uint64{1}) {
		t.Fatalf("%v; want LSN 1 lost", res)
	}
	heal()
	h.crashLanding()
	h.wrong = map[core.LBA][]byte{at[2]: make([]byte, core.BlockSize)}
	two := h.recover(disklog.ModeOpen)
	clear(h.wrong)
	if two.err == nil {
		h.put(disklog.Hot, h.chunkWrite(9, 0, 1, 9))
	}
	h.crashLanding()
	if three := h.recover(disklog.ModeOpen); three.err != nil || two.err == nil && three.holds(2) != two.holds(2) {
		t.Errorf("a start said %v, and the next %v", two, three)
	}
}
