package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
)

// The store logs an undecided write again, an entry at a time, once a window of other writes followed it. The record with the
// first blocks of such a write rots, before the writer's entry is logged again or before all the entries left are, one right after
// the other. In neither case may a restart report the chunk whole.
func TestADiskThatLostTheFirstBlocksOfAWriteLoggedAgainDoubtsIt(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		age  func(r *relogRun, v uint64)
	}{
		{"the writer's entry alone", func(r *relogRun, v uint64) { r.agePastWindow(v, 0) }},
		{"all that a restart left, no checkpoint ending meanwhile", func(r *relogRun, v uint64) {
			restart(r.harness)
			r.s.checkpointing = true
			for k := range r.items(v) {
				r.agePastWindow(v, k)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newRelogRun(t)
			r.inv.Off(invAcked)
			r.replayFrom()
			r.put(0, uint16(3*r.s.maxWrite), 1)
			v := r.s.Newest(testPool, r.z)
			its := r.items(v)
			if its[0].entry.Kind != disklog.EntryWriter || its[1].lsn != its[0].lsn+1 || its[2].lsn == its[1].lsn {
				t.Fatalf("the write's entries lie otherwise: %+v", its)
			}
			disklogtest.RotHeader(r.disk, its[1].lba, 60, 1)
			c.age(r, v)
			r.settle()
			restart(r.harness)
			if r.s.Err() != nil || r.s.LostLSN() == 0 {
				t.Fatalf("the store opens with %v, lost LSN %d", r.s.Err(), r.s.LostLSN())
			}
			got, _ := r.peerState(0, 1)
			seen := false
			for _, p := range got {
				if p.Chunk == r.z {
					seen = true
					if p.Whole != 0 {
						t.Errorf("the disk lost the first blocks of the chunk's one write and reports it whole: %+v", p)
					}
				}
			}
			if !seen {
				t.Error("the disk reports nothing of the chunk")
			}
		})
	}
}
