package chunkstore

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// overtakenRun is everyCopyRestart run until a member has settled the next peering's decision, which one more interval
// then overtakes before it activates, and on until that interval activates. It returns the overtaken interval too.
func overtakenRun(t *testing.T, recorded bool, copies int, plant replicaPlants) (r *primaryRun, idX, idY core.RequestID, x, y uint64, k uint32) {
	s, r, idX, idY, x, y := everyCopyRestart(t, recorded, copies)
	c := s.c
	for n := range c.reps {
		c.reps[n].plant = plant
	}
	settled := func() bool {
		_, e := c.table.entry(pg0)
		k = e.Interval
		return k > intervalOf(y) && r.kept[k] == nil && r.rot.peers[k].id != 0 && slices.ContainsFunc(e.Members, func(m Member) bool {
			return c.reps[c.node(m.Disk)].Store().Index().Decided(testPool, pg0.Index, uint32(len(c.table.pool(testPool).PGs))) == k
		})
	}
	next := c.s.Time()
	for end := next + 30_000_000; !settled(); {
		if c.s.Time() >= end {
			t.Fatalf("no member settled a decision after Y (%#x) before it activated", y)
		}
		if c.s.Time() >= next {
			s.publish()
			next += 1_000_000
		}
		if !c.step() {
			c.runFor(10_000)
		}
	}
	c.publish(c.next(func(t *Table) { setInterval(t, pg0, k+1) }), true)
	s.tick(30_000_000)
	if r.kept[k] != nil || r.decidedIn(intervalOf(y)) <= k {
		t.Fatalf("interval %d activated, or no interval after it did", k)
	}
	return r, idX, idY, x, y, k
}

// Regression (seed 34350262 of the rot run, under #343's fix): Y's block is bad on both members of a rep2 PG and both restart. The
// next peering finds Y in doubt on both and whole on neither, and a member that settles its decision forgets its doubt
// before the interval that activates asks. Y was lost on every copy all the same: the check excuses it, and still
// fails when no rot of the run's explains the loss.
func TestAWriteLostOnEveryCopyIsLostThoughItsPeeringIsOvertaken(t *testing.T) {
	for _, recorded := range []bool{true, false} {
		r, idX, idY, x, y, k := overtakenRun(t, recorded, 2, replicaPlants{})
		if last := r.decidedIn(intervalOf(y)); r.rot.peers[last].lostOnEveryCopy(r.chunks[0], y, func(*peerReply) bool { return false }) {
			t.Fatalf("interval %d after the overtaken %d still hears Y in doubt on both", last, k)
		}
		if !r.ackedKept(idX, x) || r.ackedKept(idY, y) {
			t.Errorf("the check does not count X (%#x) kept and Y (%#x) dropped", x, y)
		}
		if err := r.errs[invAckedKept]; (err == nil) != recorded {
			t.Errorf("rot recorded %v: the check of Y (%#x) says %v", recorded, y, err)
		}
		if got := r.c.readNow(pg0, r.chunks[0], 0, core.BlockSize); !bytes.Equal(got, r.ops[idX].data) {
			t.Errorf("read %#x after Y was lost, want X's bytes", got[0])
		}
	}
}

// An overtaken decision that wrongly drops Y, whole on one member and bad only on the other (forgetDoubt), fails the check.
func TestAWholeCopyAnOvertakenDecisionDropsIsNotExcused(t *testing.T) {
	r, _, idY, _, y, _ := overtakenRun(t, true, 1, replicaPlants{forgetDoubt: true})
	if r.ackedKept(idY, y) {
		t.Fatalf("the plant did not drop Y (%#x)", y)
	}
	if r.errs[invAckedKept] == nil {
		t.Errorf("Y (%#x) dropped while a member held it whole, and the check excuses it", y)
	}
}

// Y lost on every copy its own interval's members had is not excused while a disk a later interval took in holds it
// whole, or was not serving as the overtaken peering decided, whatever the replies said.
func TestACopyOutsideTheWritesIntervalKeepsAnOvertakenLossFromBeingExcused(t *testing.T) {
	for _, held := range []func(y uint64) []ChunkVersion{
		func(y uint64) []ChunkVersion { return []ChunkVersion{{chunkIn(pg0, 1, 0), y}} },
		func(uint64) []ChunkVersion { return nil },
	} {
		r, _, idY, _, y, k := overtakenRun(t, true, 2, replicaPlants{})
		p := r.rot.peers[k]
		p.e.Members = append(p.e.Members, Member{Disk: 3})
		delete(p.held, 3)
		if h := held(y); h != nil {
			p.held[3] = h
		}
		r.rot.peers[k] = p
		r.ackedKept(idY, y)
		if r.errs[invAckedKept] == nil {
			t.Errorf("disk 3 holding %v: Y (%#x) is excused", held(y), y)
		}
	}
}

// Both members of the overtaken interval restarted and hold X whole, gated until a decision: a copy of X is left.
func TestACopyARestartGatesCountsAsLeft(t *testing.T) {
	r, _, _, x, _, k := overtakenRun(t, true, 2, replicaPlants{})
	if p := r.rot.peers[k]; !p.copyLeft(r.chunks[0], x, k, nil) {
		t.Errorf("no copy of X (%#x) left as interval %d decided, the disks holding %v", x, k, p.held)
	}
}
