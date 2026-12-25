package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// An undecided write lies in four records: its writer's entry and three parts. The store logged the writer's entry and the first two
// parts again, a checkpoint passed their first records, and the last part has not had its turn. The new record of the middle part
// rots. No record after it names the chunk, so nothing doubts it, though the parts left have a gap. The disk must not report it whole.
func TestAMiddlePartLoggedAgainAndLostIsNotWhole(t *testing.T) {
	r := newRelogRun(t)
	r.inv.Off(invAcked)
	r.replayFrom()
	r.put(0, uint16(3*r.s.maxWrite), 1)
	v := r.s.Newest(testPool, r.z)
	last := len(r.items(v)) - 1
	was := r.items(v)[last].lsn
	r.agePastWindow(v, last-1)
	r.settle()
	r.checkpoint()
	its := r.items(v)
	if last != 3 || its[last].lsn != was {
		t.Skipf("the last part was logged again too: %d parts, at %d, before %d", last, its[last].lsn, was)
	}
	for i, it := range its {
		t.Logf("part %d: kind %v lsn %d blocks from %d, %d", i, it.entry.Kind, it.lsn, it.entry.First, it.entry.Count)
	}
	middle := its[last-1]
	r.disk.FlipBit(middle.lba, 60, 1)
	restart(r.harness)
	if r.s.Err() != nil || r.s.LostLSN() == 0 {
		t.Fatalf("the store opens with %v, lost LSN %d", r.s.Err(), r.s.LostLSN())
	}
	got, _ := r.peerState(0, 1)
	for _, p := range got {
		if p.Chunk == r.z && p.Whole != 0 {
			t.Errorf("the disk lost blocks %d to %d of the chunk's one write and reports it whole: %+v", middle.entry.First, middle.entry.First+middle.entry.Count-1, p)
			r.decide()
			if e, ok := r.s.Index().Lookup(testPool, r.z, middle.entry.First); !ok || e.LBA == 0 {
				t.Errorf("decided, block %d reads as it was before the write, zeros here, with no error; block 0 reads %d", middle.entry.First, r.readNow(r.z, 0, core.BlockSize)[0])
			}
		}
	}
}
