package disklog_test

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// commit_depth 2. LSN 2, a Raft round, has a rotted block, and one later sector of the header of LSN 3, an acknowledged write behind it, rotted. A
// start sets that header right and marks the write in doubt, in one write of one block. The power goes with only some sectors of it landed. The
// next start must still say something of LSN 3.
func TestAMarkOverAHeaderSetRightCutShortKeepsTheDoubt(t *testing.T) {
	cfg := testConfig(0)
	cfg.CommitDepth = 2
	h := slotHarness(t, 512, 8, cfg)
	h.poolBytes = 12 << 20
	h.put(disklog.Hot, h.chunkWrite(0, 0, 1, 1))
	h.submit(disklog.Hot, h.blob(disklog.BlobRaftEntries, 9, 600, 2))
	h.submit(disklog.Cold, h.chunkWrite(2, 0, 200, 3))
	h.run()
	at := placesOf(h)
	h.crashLanding()
	h.disk.FlipBit(at[2]+1, 7, 1)
	h.disk.FlipBit(at[3], 600, 1)
	im := h.image(nil)
	says := func(res *recovered) bool {
		for _, e := range res.doubted {
			if e.Chunk == chunkOf(2) {
				return true
			}
		}
		return res.err != nil || res.durable >= 3 || len(res.lostRecords) > 0
	}
	h.load(im)
	if res := h.recover(disklog.ModeOpen); !says(res) {
		t.Fatalf("no cut: %v, and no word of LSN 3", res)
	}
	silent, first := 0, -1
	for landed := range 256 {
		h.load(im)
		_, cut := h.recoverOnce(disklog.ModeOpen, func(a core.Action) bool {
			if a.Kind != core.ActDiskFsync || a.Settle {
				return false
			}
			h.disk.CrashSectors(func(_ int, l core.LBA, s int) bool { return l == at[3] && landed>>s&1 != 0 })
			return true
		})
		if !cut {
			t.Fatal("no flush")
		}
		if res := h.recover(disklog.ModeOpen); !says(res) {
			if silent++; first < 0 {
				first = landed
			}
		}
	}
	if silent > 0 {
		t.Errorf("%d of 256 ways the write landed leave acknowledged LSN 3 without a word, sectors %08b first", silent, first)
	}
}
