package disklog_test

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// Acknowledged writes open a segment, and the log stops with nothing in flight. One start gets zeros for that segment's first two blocks, one read of 8 KiB, and
// opens without them. Once the blocks read well again, a start has every write back, or refuses the disk, or says that a record was dropped: it does not go on
// with some of them and no word of the others.
func TestAcknowledgedWritesOneStartDidNotSeeAreNotDroppedUnsaid(t *testing.T) {
	t.Parallel()
	version := func(res *recovered, idx int) (last uint64) {
		for _, ev := range res.replayed {
			for _, e := range ev.Entries {
				if e.Chunk == chunkOf(uint32(idx)) {
					last = e.Version
				}
			}
		}
		return last
	}
	for _, writes := range []int{1, 2, 3} {
		for since := range 3 {
			t.Run(fmt.Sprintf("%d acknowledged, %d writes since", writes, since), func(t *testing.T) {
				h := slotHarness(t, core.BlocksPerChunk, 24, testConfig(0))
				h.put(disklog.Hot, h.chunkWrite(5, 0, 1, 1))
				h.checkpointAll()
				h.put(disklog.Cold, h.chunkWrite(5, 0, 1, 5))
				for v := 1; v < writes; v++ {
					h.put(disklog.Cold, h.chunkWrite(uint32(5+v), 0, 1, 5))
				}
				at := h.geo.LBA(h.laneOpen("cold"), 0)
				h.crashLanding()
				h.wrong = map[core.LBA][]byte{at: make([]byte, core.BlockSize), at + 1: make([]byte, core.BlockSize)}
				if one := h.recover(disklog.ModeOpen); one.err != nil || version(one, 5) != 1 {
					t.Fatalf("setup: %v", one)
				}
				for v := range since {
					h.put(disklog.Hot, h.chunkWrite(uint32(20+v), 0, 1, 9))
				}
				h.crashLanding()
				clear(h.wrong)
				res := h.recover(disklog.ModeOpen)
				if res.err != nil || len(res.lostRecords) > 0 || len(res.outranked) > 0 || res.headerless != 0 {
					return
				}
				for v := range writes {
					if got := version(res, 5+v); got != 5 {
						t.Errorf("acknowledged write %d of %d is gone with no word, chunk %d is at version %d: %v", v+1, writes, 5+v, got, res)
					}
				}
			})
		}
	}
}
