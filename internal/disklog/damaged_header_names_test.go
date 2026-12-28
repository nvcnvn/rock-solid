package disklog_test

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// commit_depth 2. LSNs 2 and 3 went out together and LSN 4 behind them, each acknowledged. The block of LSN 4's header is damaged in its entries and its
// last sector, so its LSN and the one it names durable read as written; LSN 2's header reads as zeros at one start. That start tells of a loss or is refused
// with nothing written: LSN 3, which reads well, does not go without a word.
func TestADamagedHeaderWhoseLSNsReadAsWrittenProvesTheRecordsBeforeIt(t *testing.T) {
	cfg := testConfig(0)
	cfg.CommitDepth = 2
	h := slotHarness(t, 1024, 12, cfg)
	h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
	h.submit(disklog.Cold, h.chunkWrite(2, 0, 1, 2))
	h.submit(disklog.Hot, h.chunkWrite(3, 0, 1, 3))
	h.run()
	h.put(disklog.Hot, h.chunkWrite(4, 0, 1, 4))
	at := placesOf(h)
	h.crashLanding()
	b := slices.Clone(h.disk.Durable(at[4]))
	b[70] ^= 0x40
	b[core.BlockSize-1] ^= 0x01
	h.disk.Put(at[4], b)
	h.wrong = map[core.LBA][]byte{at[2]: make([]byte, core.BlockSize)}
	one := h.recover(disklog.ModeOpen)
	clear(h.wrong)
	h.crashLanding()
	two := h.recover(disklog.ModeOpen)
	if one.err == nil && len(one.lostRecords) == 0 && !one.holds(3) || one.err != nil && len(one.wrote) > 0 || two.err != nil || !two.holds(3) {
		t.Errorf("start 1: %v\nstart 2: %v\nchunk 3 was acknowledged and reads well", one, two)
	}
}
