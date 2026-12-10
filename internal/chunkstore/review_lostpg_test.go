package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// Review (doubtdurable): a replay past a lost record answers every PG lost until its next
// decision, as the epoch model's lost[d] = PG does across restarts. PG 1's only write sat in the
// lost record, so no entry after it names a chunk of PG 1: once a checkpoint passes the record,
// the second restart must still answer PG 1 lost.
func TestReviewAPGWrittenOnlyInALostRecordStaysLostPastACheckpoint(t *testing.T) {
	h := newRecoveryHarness(t)
	pg1 := core.PGID{Pool: testPool, Index: 1}
	a, c := chunkIn(pg0, 2, 0), chunkIn(pg1, 2, 0)
	h.sync(h.memberWrite(a, 0, 1, MakeVersion(3, 1), 1))
	h.sync(h.memberWrite(c, 0, 1, MakeVersion(3, 1), 2))
	x, ok := h.s.Index().Lookup(testPool, c, 0)
	if !ok || x.Header == 0 {
		t.Fatal("no mapping of c's block")
	}
	h.sync(h.memberWrite(a, 1, 1, MakeVersion(3, 2), 3))
	h.disk.StickyBad(x.Header, x.Header, sim.DamageRead)
	h.inv.Off(invReplay)
	h.inv.Off(invReads)
	h.inv.Off(invAcked)
	restart(h)
	lost := h.s.LostLSN()
	if h.s.Err() != nil || lost == 0 || !h.s.LostPG(testPool, 1, 2) {
		t.Fatalf("the store opens with %v, lost LSN %d, PG 1 lost %v; want open past a lost record", h.s.Err(), lost, h.s.LostPG(testPool, 1, 2))
	}
	for i := uint32(1); h.s.Log().ReplayFloor() <= lost; i++ {
		if i == 500 {
			t.Fatalf("replay floor %d, not past the lost record %d after %d writes", h.s.Log().ReplayFloor(), lost, i)
		}
		h.sync(h.memberWrite(a, uint16(i%8), 1, MakeVersion(4, i), byte(i)))
	}
	restart(h)
	if h.s.Err() != nil || h.s.LostLSN() != 0 {
		t.Fatalf("the second open: %v, lost LSN %d; want a replay past the checkpoint alone", h.s.Err(), h.s.LostLSN())
	}
	if !h.s.LostPG(testPool, 1, 2) {
		t.Fatal("PG 1, whose only write the lost record held, is no longer lost after a checkpoint and a second restart")
	}
}
