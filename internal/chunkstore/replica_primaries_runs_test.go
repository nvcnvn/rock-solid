package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// Sub-block spike M6 on replicas: two clients pipeline 8 writes each to two chunks while the authority moves the PG's primary, to members that stayed live throughout or, in half the seeds, to members marked up again that missed writes, marks replicas down and up, restarts the primary, formats a member again and drains a disk of four and ends the drain, moving members. Every acknowledged version is kept, members hold the same bytes under a version, every member that lists nothing maps the kept writes applied in version order, and no move removes a leaving member while another member lacks an acknowledged version.
func TestPeeringKeepsAcknowledgedWritesAcrossPrimaries(t *testing.T) {
	t.Parallel()
	seeds.Run(t, 0, 10, func(seed uint64) {
		if err := runPrimaries(t, seed, nil); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}

// The same run at min_live 1, where a primary may be a chunk's one clean copy while its members list it.
func TestPeeringKeepsAcknowledgedWritesAcrossPrimariesAtMinLiveOne(t *testing.T) {
	t.Parallel()
	seeds.Run(t, 0, 10, func(seed uint64) {
		if _, err := runPrimaryRunAt(t, seed, nil, false, 1); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}

// The same run with every table computed and committed by the real control plane, meta.Control at
// the leader of a three-replica group, from the replicas' heartbeats, asks, activations and recovered
// reports, the operator's edits and drains through its calls, and a disk marked down by cutting its
// node off from the control plane, whose detector marks it down once silent and up once it heartbeats.
// That delay lets an edit move a primary while it stays up, so it can restart holding in part a
// version the other members hold whole, as TestAMemberHoldingAVersionInPartDoesNotVetoIt scripts.
func TestPeeringKeepsAcknowledgedWritesAcrossPrimariesOnTheRealGroup(t *testing.T) {
	t.Parallel()
	seeds.Run(t, 0, 10, func(seed uint64) {
		if _, err := runPrimaryRunOn(t, seed, nil, false, 2, true, false, true, nil); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}

// A primary that peers holds a client's write that arrives twice once: each copy held keeps its pool buffer.
func TestAPeeringPrimaryHoldsAResentWriteOnce(t *testing.T) {
	t.Parallel()
	for _, planted := range []bool{false, true} {
		c := newRCluster(t, rtable(4, 2))
		c.planted = planted
		c.untilActive()
		_, e := c.table.entry(pg0)
		lead, _ := e.primary()
		p := c.node(lead)
		c.reps[p].plant.holdResends = planted
		for n := range uint32(len(c.reps)) {
			if n != uint32(p) {
				c.s.Partition(uint32(p), n, true)
				c.s.Partition(n, uint32(p), true)
			}
		}
		c.publish(c.next(func(t *Table) { setInterval(t, pg0, e.Interval+1) }), false)
		ch := chunkIn(pg0, 4, 0)
		id := c.write(pg0, ch, 0, []byte{1})
		c.resend(id, pg0, ch, 0, []byte{1})
		c.runFor(100_000)
		held := 0
		for _, l := range c.reps[p].leads {
			held += len(l.held)
		}
		if err := c.oneHeldCopy(); held == 0 || (err != nil) != planted {
			t.Errorf("planted %v: %d held, %v", planted, held, err)
		}
	}
}

// Seed 67 formats node 1's disk again, crashes cut that format and the next short, and the disk comes back as disk 7 while the table still names gone disk 6 a down member no node serves: the run must not mark it up.
func TestPeeringNeverMarksUpADiskNoNodeServes(t *testing.T) {
	t.Parallel()
	if _, err := runPrimaryRunOn(t, 67, nil, false, 2, false, false, false, nil); err != nil {
		t.Fatal(err)
	}
}

// Seed 194 orders a write in interval 3 while one member lists its chunk, and the primary answers it OK while it peers
// interval 4, whose list names the primary's own copy: a list persisted for a later interval than the one answering does
// not uncount a member that logged the version.
func TestAnOKAnsweredWhileThePrimaryPeersCountsItsOwnLoggedCopy(t *testing.T) {
	t.Parallel()
	if _, err := runPrimaryRunOn(t, 194, nil, false, 2, false, false, false, nil); err != nil {
		t.Fatal(err)
	}
}
