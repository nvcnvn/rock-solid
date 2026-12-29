package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// The disk's newest record, sound, is a decision and the first of its segment, whose header block reads as zeros. The start forgets the decision without a word, as where a
// power cut landed the record and not the header written with it. No write goes with it, as the interval serves nobody before a table records it active (#587).
func TestADecisionFirstInItsSegmentGoesWithTheSegmentsHeader(t *testing.T) {
	t.Parallel()
	const seg = 256
	for blocks := uint16(1); blocks <= 14; blocks++ {
		h := newRecoveryHarnessOn(t, disklog.Geometry{SegmentBlocks: seg, SegmentCount: 512})
		h.inv.Off(invReplay)
		h.inv.Off(invReads)
		h.inv.Off(invAcked)
		h.oracle = nil
		b := core.ChunkID{Volume: 1, Inode: 7, Index: 2}
		h.sync(h.persist(0, 1, 3, nil))
		for i := range uint32(17) {
			n := uint16(14)
			if i == 16 {
				n = blocks
			}
			h.sync(h.numbered(b, 0, n, MakeVersion(3, i+1), byte(i)))
		}
		h.sync(h.persist(0, 1, 4, nil))
		at, _ := newestRecord(h.disk, seg)
		if at%seg != 1 {
			continue
		}
		h.zero(at - 1)
		restart(h)
		if d, lost := h.s.Decided(testPool, 0, 1), h.s.LostPG(testPool, 0, 1); d != 3 || lost {
			t.Errorf("the disk names decision %d, lost %v: want 3 and not lost, as after a power cut", d, lost)
		}
		return
	}
	t.Fatal("no decision is the first record of its segment")
}
