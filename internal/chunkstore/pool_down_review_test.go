package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// Every disk leads a PG and is a member of two others, under writes of 4 KiB to 4 MiB that would fill every pool. Disk 3 goes down for half a second and
// comes back lacking chunks, which recovery copies beside the writes. Every writer is answered, and no disk fails a copy.
func TestEveryWriterGoesOnBesideARecovery(t *testing.T) {
	rng := core.NewRand(1)
	s := newRoomLoad(t, [3]uint32{1, 2, 3}, [3]uint32{2, 3, 4}, [3]uint32{3, 4, 1}, [3]uint32{4, 1, 2})
	sizes := []int{1, 4, 32, 77, 256, 600, 1024}
	for pg := range uint32(4) {
		if pg == 2 {
			continue
		}
		for held := 0; held < 45*256; {
			b := sizes[rng.Below(uint64(len(sizes)))]
			s.add(pg, b, 1)
			held += b
		}
	}
	report := func(when string) {
		done, worst := s.total(0, 4)
		t.Logf("%s: %d answers, slowest %d ms, refused %d, asks %d", when, done, worst/1000, s.refused, len(s.asks))
	}
	s.run(sec / 2)
	report("all up")
	s.publish(s.next(func(t *Table) { mark(t, pg0, 3, MarkDown); mark(t, core.PGID{Pool: testPool, Index: 1}, 3, MarkDown) }), true)
	s.run(sec / 2)
	report("disk 3 down")
	s.publish(s.next(func(t *Table) { mark(t, pg0, 3, MarkUp); mark(t, core.PGID{Pool: testPool, Index: 1}, 3, MarkUp) }), true)
	s.run(sec / 2)
	report("disk 3 back")
	s.run(13 * sec / 4)
	report("at the end")
	for _, q := range s.reqs {
		if q.done == 0 {
			t.Errorf("a writer of %d KiB to PG %d had no answer", q.blocks*4, q.pg.Index)
		}
	}
	if len(s.asks) > 0 {
		t.Errorf("an interval ended: %+v", s.asks[0])
	}
}
