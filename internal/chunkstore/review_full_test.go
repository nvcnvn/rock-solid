package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A disk with no free segment gives a lost record up as any other does: it opens, the record stays lost once its header reads
// well again, and the chunk logged after it reports the same at each start.
func TestReviewAFullDiskKeepsALostRecordLost(t *testing.T) {
	for _, full := range []bool{false, true} {
		h := newRecoveryHarness(t)
		a := core.ChunkID{Volume: 1, Inode: 7, Index: 1}
		h.sync(h.persist(0, 1, 3, nil))
		h.sync(h.numbered(a, 0, 1, MakeVersion(3, 1), 1))
		h.sync(h.numbered(a, 0, 1, MakeVersion(3, 2), 2))
		x, _ := h.s.Index().Lookup(testPool, a, 0)
		h.sync(h.numbered(a, 1, 1, MakeVersion(3, 3), 3))
		h.inv.Off(invReplay)
		h.inv.Off(invReads)
		h.inv.Off(invAcked)
		h.cfg.Log.Plants.NoRoom = full
		sound := h.disk.Read(x.Header, 1)
		h.disk.FlipBit(x.Header, 60, 1)
		for start := range 3 {
			restart(h)
			if h.s.Err() != nil || h.s.LostLSN() == 0 || len(h.s.GivenUp()) != 1 || h.s.GivenUp()[0].LBA != x.Header {
				t.Fatalf("full %v, start %d: opens with %v, lost LSN %d, given up %v", full, start, h.s.Err(), h.s.LostLSN(), h.s.GivenUp())
			}
			got, _ := h.peerState(0, 1)
			if len(got) != 1 || got[0].Whole != 0 || got[0].Doubt != MakeVersion(3, 3) {
				t.Errorf("full %v, start %d: reported %+v", full, start, got)
			}
			if start == 0 {
				if string(h.disk.Read(x.Header, 1)) == string(sound) {
					t.Fatal("the header is sound at once")
				}
				h.disk.FlipBit(x.Header, 60, 1)
			}
		}
	}
}
