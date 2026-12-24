package disklog_test

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
)

// Both reads of the last acknowledged header come back wrong at one start, which drops the round without a word and
// leaves its header where it lies. Rounds are acknowledged after it in the same lane. At the next start the header
// reads well: what was acknowledged since is still there. The round carries its data and the later one is of its lane,
// or it writes a chunk slot, whose segment, free once it is dropped, a later round of another lane opens.
func TestAHeaderMisreadForAWholeStartCostsNoLaterRound(t *testing.T) {
	for _, slot := range []bool{false, true} {
		lane := disklog.Hot
		h := slotHarness(t, core.BlocksPerChunk, 8, testConfig(128))
		at := 600
		if slot {
			lane = disklog.Cold
			h.put(disklog.Hot, h.whole(2, 2, chunkData(2, 1)))
		} else {
			h.put(disklog.Cold, h.write(1, 1, 1))
			h.put(disklog.Hot, h.write(2, 120, 2))
		}
		ds := h.eventsOf(disklog.Durable)
		rec := ds[len(ds)-1]
		h.disk.Flush()
		disklogtest.RotHeader(h.disk, rec.LBA, at, 1)
		first := h.reopen()
		h.disk.FlipBit(rec.LBA, at, 1)
		h.put(lane, h.write(3, 120, 3))
		acked := h.log.DurableLSN()
		h.disk.Flush()
		if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable != acked {
			t.Errorf("slot %v: the first start opened at LSN %d of %d, lost %d, headerless %d; the next at LSN %d of %d, %v, lost %d, headerless %d, %d writes in doubt",
				slot, first.durable, rec.LSN, first.lost, first.headerless, res.durable, acked, res.err, res.lost, res.headerless, len(res.doubted))
		}
	}
}
