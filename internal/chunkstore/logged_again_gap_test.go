package chunkstore

import "testing"

// loggedAgainInPart is an undecided write of z in a record for its writer's entry and one for each of its parts, that the store
// logged again but for the last part, with a checkpoint past the first records of the others. It returns the write's
// items. As many other writes as before says go ahead of it, so that its last part takes a later round than the part before.
func loggedAgainInPart(t *testing.T, before, parts int) (*relogRun, []item) {
	t.Helper()
	r := newRelogRun(t)
	r.inv.Off(invAcked)
	r.replayFrom()
	for range before {
		r.other()
	}
	r.put(0, uint16(parts)*r.s.maxWrite, 1)
	v := r.s.Newest(testPool, r.z)
	last := len(r.items(v)) - 1
	was := r.items(v)[last].lsn
	r.agePastWindow(v, last-1)
	r.settle()
	r.checkpoint()
	its := r.items(v)
	if last != parts || its[last].lsn != was || its[last-1].lsn < was {
		t.Fatalf("the write's entries lie otherwise: %+v", its)
	}
	return r, its
}

// reportsNotWhole fails the test when the store, restarted past a lost record, reports z whole.
func (r *relogRun) reportsNotWhole(lost *item) {
	r.t.Helper()
	if r.s.Err() != nil || r.s.LostLSN() == 0 {
		r.t.Fatalf("the store opens with %v, lost LSN %d", r.s.Err(), r.s.LostLSN())
	}
	got, _ := r.peerState(0, 1)
	seen := false
	for _, p := range got {
		if p.Chunk != r.z {
			continue
		}
		seen = true
		if p.Whole != 0 {
			r.t.Errorf("the disk lost blocks %d to %d of the chunk's one write and reports it whole: %+v", lost.entry.First, lost.entry.First+lost.entry.Count-1, p)
		}
	}
	if !seen {
		r.t.Error("the disk reports nothing of the chunk")
	}
}

// The new record of the middle part rots. No record after it names the chunk, but the parts left have a gap.
func TestAMiddlePartLoggedAgainAndLostIsNotWhole(t *testing.T) {
	t.Parallel()
	r, its := loggedAgainInPart(t, 0, 3)
	r.disk.FlipBit(its[2].lba, 60, 1)
	restart(r.harness)
	r.reportsNotWhole(&its[2])
}

// The new record of the first blocks rots instead. What is left is the last part, and only the writer's entry,
// logged again and so past it, tells that the write began earlier.
func TestTheFirstBlocksLoggedAgainAndLostAreNotWhole(t *testing.T) {
	t.Parallel()
	r, its := loggedAgainInPart(t, 16, 2)
	r.disk.FlipBit(its[1].lba, 60, 1)
	restart(r.harness)
	r.reportsNotWhole(&its[1])
}

// A middle part is lost as above, and the PG's next decision keeps the write and is logged before the restart: its replay maps the parts left.
func TestAMiddlePartLostBeforeTheDecisionThatKeptItIsNotWhole(t *testing.T) {
	t.Parallel()
	r, its := loggedAgainInPart(t, 0, 3)
	middle := its[2]
	r.decide()
	r.disk.FlipBit(middle.lba, 60, 1)
	restart(r.harness)
	r.reportsNotWhole(&middle)
}

// Every entry of a write that starts past block 0 was logged again, each in a record of its own, and a later record of another
// chunk is lost. Nothing of the write can have been in it, so the disk reports it whole.
func TestAWriteLoggedAgainInFullIsWholePastALaterLostRecord(t *testing.T) {
	t.Parallel()
	r := newRelogRun(t)
	r.inv.Off(invAcked)
	r.replayFrom()
	r.put(8, uint16(2*r.s.maxWrite), 1)
	v := r.s.Newest(testPool, r.z)
	r.agePastWindow(v, len(r.items(v))-1)
	r.settle()
	r.other()
	r.settle()
	its := r.items(v)
	x, _ := r.s.Index().Lookup(testPool, chunk(1), uint16(r.n%16*4))
	if its[1].lsn <= its[0].lsn || its[1].entry.First == 0 || x.Header == 0 {
		t.Fatalf("the write's entries lie otherwise: %+v", its)
	}
	r.disk.FlipBit(x.Header, 60, 1)
	restart(r.harness)
	if r.s.Err() != nil || r.s.LostLSN() <= its[len(its)-1].lsn {
		t.Fatalf("the store opens with %v, lost LSN %d; want one past %d", r.s.Err(), r.s.LostLSN(), its[len(its)-1].lsn)
	}
	got, _ := r.peerState(0, 1)
	for _, p := range got {
		if p.Chunk == r.z && p.Whole != v {
			t.Errorf("the disk holds the chunk's one write whole and reports %+v", p)
		}
	}
}
