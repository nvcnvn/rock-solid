package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// The cases of the review's question 1 and 3 that the author's tests leave out. Each ends with records lost and asks what the disk reports of z.
func TestReviewMidpartCases(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		// run leaves the store restarted past a lost record; whole is the version it may report at most.
		run func(r *relogRun) (whole uint64)
	}{
		{"every part logged again twice, a middle one lost the second time", func(r *relogRun) uint64 {
			r.put(0, 3*r.s.maxWrite, 1)
			v := r.s.Newest(testPool, r.z)
			n := len(r.items(v)) - 1
			r.agePastWindow(v, n)
			r.agePastWindow(v, n-1)
			r.settle()
			r.checkpoint()
			r.disk.FlipBit(r.items(v)[n-1].lba, 60, 1)
			restart(r.harness)
			return 0
		}},
		{"a restart between two parts logged again, the first blocks lost", func(r *relogRun) uint64 {
			for range 16 {
				r.other()
			}
			r.put(8, 3*r.s.maxWrite, 1)
			v := r.s.Newest(testPool, r.z)
			r.agePastWindow(v, 0)
			r.queue = r.queue[:0]
			restart(r.harness)
			r.agePastWindow(v, 1)
			r.settle()
			r.checkpoint()
			r.disk.FlipBit(r.items(v)[1].lba, 60, 1)
			restart(r.harness)
			return 0
		}},
		{"two lost records, the writer's and the first blocks'", func(r *relogRun) uint64 {
			r.put(8, 3*r.s.maxWrite, 1)
			v := r.s.Newest(testPool, r.z)
			r.agePastWindow(v, 1)
			r.settle()
			r.checkpoint()
			for _, it := range r.items(v)[:2] {
				r.disk.FlipBit(it.lba, 60, 1)
			}
			restart(r.harness)
			return 0
		}},
		{"a middle part lost under a second write over the whole range", func(r *relogRun) uint64 {
			r.put(0, 3*r.s.maxWrite, 1)
			v := r.s.Newest(testPool, r.z)
			r.half()
			r.put(8, 2, 2)
			r.agePastWindow(v, len(r.items(v))-2)
			r.settle()
			r.checkpoint()
			r.disk.FlipBit(r.items(v)[2].lba, 60, 1)
			restart(r.harness)
			return 0
		}},
		{"a middle part lost, then the parts left logged again and a checkpoint past the lost record, and a second restart", func(r *relogRun) uint64 {
			r.put(0, 3*r.s.maxWrite, 1)
			v := r.s.Newest(testPool, r.z)
			r.agePastWindow(v, 2)
			r.settle()
			r.checkpoint()
			r.disk.FlipBit(r.items(v)[2].lba, 60, 1)
			restart(r.harness)
			for range 6 {
				r.half()
			}
			r.checkpoint()
			restart(r.harness)
			return 0
		}},
		{"a middle part lost before a decision, twice restarted", func(r *relogRun) uint64 {
			r.put(0, 3*r.s.maxWrite, 1)
			v := r.s.Newest(testPool, r.z)
			r.agePastWindow(v, 2)
			r.settle()
			r.checkpoint()
			middle := r.items(v)[2]
			r.decide()
			r.disk.FlipBit(middle.lba, 60, 1)
			restart(r.harness)
			restart(r.harness)
			return 0
		}},
		{"a middle part lost before the decision of a PG of another count", func(r *relogRun) uint64 {
			r.put(0, 3*r.s.maxWrite, 1)
			v := r.s.Newest(testPool, r.z)
			r.agePastWindow(v, 2)
			r.settle()
			r.checkpoint()
			middle := r.items(v)[2]
			r.sync(r.persist(core.PGIndexOf(r.z.Hash(), 4), 4, 3, nil))
			r.settleChunk(r.z, r.s.Settled(testPool, r.z))
			r.disk.FlipBit(middle.lba, 60, 1)
			restart(r.harness)
			return 0
		}},
		{"a middle part lost before the marker that drops the write for an older image", func(r *relogRun) uint64 {
			r.put(0, 2, 1)
			old := r.s.Newest(testPool, r.z)
			r.put(0, 3*r.s.maxWrite, 2)
			v := r.s.Newest(testPool, r.z)
			r.agePastWindow(v, 2)
			r.settle()
			r.checkpoint()
			middle := r.items(v)[2]
			id := r.id()
			r.s.Persist(&r.ctx, id, testPool, 0, 1, 3, nil, []ChunkVersion{{Chunk: r.z, Version: old}}, &r.out)
			r.take()
			r.sync(id)
			r.settleChunk(r.z, old)
			r.disk.FlipBit(middle.lba, 60, 1)
			restart(r.harness)
			return old
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newRelogRun(t)
			r.inv.Off(invAcked)
			r.replayFrom()
			most := c.run(r)
			if r.s.Err() != nil {
				t.Fatal(r.s.Err())
			}
			got, _ := r.peerState(0, 1)
			for _, p := range got {
				if p.Chunk == r.z {
					t.Logf("lost LSN %d, reports %+v", r.s.LostLSN(), p)
					if p.Whole > most {
						t.Errorf("a part of the write is lost, and the disk reports %+v; want at most %#x whole", p, most)
					}
				}
			}
		})
	}
}
