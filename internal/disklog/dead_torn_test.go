package disklog_test

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
)

// The newest acknowledged record's header is longer than a block, a chunk slot's, and its LSN rotted, its parity too. A start calls it lost
// and writes over its first block, whose last sector holds checksums of the record. The power goes at one of that start's flushes, with some
// sectors of the block landed, each whole or not at all. Every later start calls the record lost too, also when the parity reads well again:
// it is proven by its own first block alone, and the write it held was acknowledged.
func TestATornWriteOverALostRecordLeavesItLost(t *testing.T) {
	h := slotHarness(t, 2048, 12, testConfig(0))
	h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
	h.put(disklog.Hot, h.whole(2, 2, chunkData(2, 2)))
	at := h.eventsOf(disklog.Durable)[1].LBA
	h.crashLanding()
	parity := slices.Clone(h.disk.Durable(at + 1))
	disklogtest.RotHeader(h.disk, at, lsnByte+1, 0xa8)
	im := h.image(nil)
	subsets := []int{0, 0xff}
	for s := range 8 {
		subsets = append(subsets, 1<<s, 0xff&^(1<<s))
	}
	for flush := 1; flush <= 2; flush++ {
		for _, landed := range subsets {
			h.load(im)
			n := 0
			_, crashed := h.recoverOnce(disklog.ModeOpen, func(a core.Action) bool {
				if a.Kind != core.ActDiskFsync || a.Settle {
					return false
				}
				if n++; n < flush {
					return false
				}
				h.disk.CrashSectors(func(_ int, lba core.LBA, s int) bool { return lba == at && landed>>s&1 != 0 })
				return true
			})
			if !crashed {
				t.Fatalf("the first start made no flush %d", flush)
			}
			if flush == 2 {
				h.disk.Put(at+1, parity)
			}
			for start := 1; start <= 2; start++ {
				if res := h.recover(disklog.ModeOpen); res.err != nil || !slices.Equal(lostLSNs(res), []uint64{2}) {
					t.Fatalf("flush %d cut, sectors %08b of the write over it landed, start %d after it: %v; want LSN 2 lost", flush, landed, start, res)
				}
				h.crashLanding()
			}
		}
	}
}
