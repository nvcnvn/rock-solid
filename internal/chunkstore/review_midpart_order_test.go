package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// An undecided write from block 0 on was logged again up to its first blocks when the new record of its writer's entry rots. The restart
// finds the entry's first record, so the copy is whole, and says so. That leaves the writer older than the first blocks but no newer than the parts after
// them, so the store logs the writer, those parts and then the first blocks again. Their record rots too: the writer lies before the parts left, no entry of
// the chunk follows the lost record, and the first blocks are gone. The disk must not report the chunk whole.
func TestReviewMidpartTheFirstBlocksLoggedAgainAfterTheRestAreMissed(t *testing.T) {
	t.Parallel()
	r := newRelogRun(t)
	r.inv.Off(invAcked)
	r.replayFrom()
	r.put(0, 3*r.s.maxWrite, 1)
	v := r.s.Newest(testPool, r.z)
	first := r.items(v)[0].lsn
	r.s.checkpointing = true // no checkpoint ends between the two entries logged again and the restart
	r.agePastWindow(v, 1)
	r.queue = r.queue[:0] // the crash comes before the next part is logged again
	its := r.items(v)
	if its[0].lsn == first || its[1].lsn < its[0].lsn || its[2].lsn > its[0].lsn {
		t.Fatalf("the write's entries lie otherwise: LSNs %d %d %d", its[0].lsn, its[1].lsn, its[2].lsn)
	}
	r.disk.FlipBit(its[0].lba, 60, 1)
	restart(r.harness)
	if r.s.Err() != nil || r.s.LostLSN() == 0 {
		t.Fatalf("the store opens with %v, lost LSN %d", r.s.Err(), r.s.LostLSN())
	}
	r.agePastWindow(v, 1)
	r.settle()
	r.checkpoint()
	its = r.items(v)
	t.Logf("LSNs: writer %d, first blocks %d, then %d and %d", its[0].lsn, its[1].lsn, its[2].lsn, its[3].lsn)
	r.disk.FlipBit(its[1].lba, 60, 1)
	restart(r.harness)
	if r.s.Err() != nil || r.s.LostLSN() == 0 {
		t.Fatalf("the store opens with %v, lost LSN %d", r.s.Err(), r.s.LostLSN())
	}
	got, _ := r.peerState(0, 1)
	for _, p := range got {
		if p.Chunk != r.z {
			continue
		}
		if p.Whole != 0 {
			r.decide()
			t.Errorf("the disk lost the first blocks of the chunk's one write and reports it whole: %+v; decided, block 0 reads %d, want 1", p, r.readNow(r.z, 0, core.BlockSize)[0])
		}
	}
}
