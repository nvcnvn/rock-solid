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

// LSNs 3 and 4 are lost in two lanes, beside LSN 1, which the index reads and whose header fails its reads too. By what that start reads LSN 4 may have lain in
// front of LSN 3's place, and its dead header names LSN 4. At the next start LSN 1 reads well, so LSN 4 cannot have lain there, and the header at its own place
// reads as zeros. The dead header left stands for one of the two: that start refuses the disk with nothing written, or says what each later one says.
func TestADeadHeaderThatNamesAnotherRecordStandsForOne(t *testing.T) {
	h := slotHarness(t, 256, 16, testConfig(0))
	h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
	h.put(disklog.Cold, h.chunkWrite(2, 0, 120, 2))
	h.put(disklog.Hot, h.chunkWrite(3, 0, 2, 3))
	h.put(disklog.Cold, h.chunkWrite(4, 0, 3, 4))
	at := placesOf(h)
	checkpointAt(t, h, 2)
	h.put(disklog.Hot, h.chunkWrite(80, 0, 1, 80))
	h.crashLanding()
	h.inUse = []core.LBA{at[1], at[1] + 1}
	heal := h.failReads(at[1], at[3], at[4])
	both := []uint64{3, 4}
	if one := h.recover(disklog.ModeOpen); one.err != nil || !slices.Equal(lostLSNs(one), both) {
		t.Fatalf("start 1: %v; want LSNs 3 and 4 lost", one)
	}
	heal()
	h.crashLanding()
	h.wrong = map[core.LBA][]byte{at[4]: make([]byte, core.BlockSize)}
	two := h.recover(disklog.ModeOpen)
	clear(h.wrong)
	h.crashLanding()
	if three := h.recover(disklog.ModeOpen); three.err != nil || !slices.Equal(lostLSNs(three), both) {
		t.Fatalf("start 2: %v, start 3: %v; want LSNs 3 and 4 lost", two, three)
	}
}
