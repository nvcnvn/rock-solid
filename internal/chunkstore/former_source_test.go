package chunkstore

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// formerSourceRun writes chunk ch on members 1, 2, 3 and leaving member 4, rots the write's block on 1, 2 and 3 and
// restarts them, which puts it in doubt, then removes disk 4, which alone holds the write whole (the epoch model's
// FormerSourcePlans). Unless heard, disk 4 is cut off from the primary until the removal's interval activated, so its
// peering decides without it. It returns the read's status and the block's first byte once the interval had time to
// recover.
func formerSourceRun(t *testing.T, heard, formerNoSource bool) (Status, byte) {
	tbl := rtable(1, 2)
	tbl.Pools[0].PGs[0].Members = append(tbl.Pools[0].PGs[0].Members, Member{Disk: 4, Leaving: true})
	c := newRCluster(t, tbl)
	c.replicaPlants.formerNoSource = formerNoSource
	ch := chunkIn(pg0, 1, 0)
	id := c.write(pg0, ch, 0, bytes.Repeat([]byte{7}, core.BlockSize))
	c.until(id)
	if rp := c.reply(id); rp.Status != StatusOK {
		t.Fatalf("the write answered %+v", rp)
	}
	for d := range 3 {
		c.rotAt(d, ch, 0, sim.DamageRead)
	}
	for d := range uint32(3) {
		c.s.Crash(d, func(int, int, core.LBA) bool { return false })
		c.s.Restart(d)
	}
	for d := range 3 {
		for i := 0; !c.s.Node(uint32(d)).Up() || c.reps[d].Store().phase != serving; i++ {
			if i > 1_000_000 || !c.step() {
				t.Fatalf("disk %d never served again", d+1)
			}
		}
	}
	p := uint32(c.primary(pg0))
	if !heard {
		c.s.Partition(p, 3, false)
	}
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 2)
		_, e := t.entry(pg0)
		e.Members = e.Members[:3]
	}), true)
	c.runFor(2 * RetryAfter)
	if !heard {
		if l := c.reps[p].lead(pg0); l < 0 || !c.reps[p].leads[l].active {
			t.Fatal("the removal's interval did not activate without disk 4")
		}
		c.s.Heal(p, 3)
		c.runFor(2 * RetryAfter)
	}
	grantAsked(c)
	id = c.read(pg0, ch, 0, 1, c.primary(pg0))
	c.until(id)
	rp := c.reply(id)
	if rp.Status != StatusOK {
		return rp.Status, 0
	}
	return rp.Status, c.cl.data[id][0]
}

// Regression (#323, seed 1113 of the rot run): an acknowledged write rots unseen on every member, the
// interval removes the leaving member that holds it whole, and the members restart with it in doubt.
// Recovery reads it from the former member at the kept version, whether or not the removal's peering
// heard that disk, so the write reads back rather than being unfound with every disk kept.
func TestAWriteAFormerMemberAloneHoldsWholeIsRecoveredFromIt(t *testing.T) {
	t.Parallel()
	for _, heard := range []bool{true, false} {
		if st, b := formerSourceRun(t, heard, false); st != StatusOK || b != 7 {
			t.Fatalf("heard %v: the write reads back as status %v, byte %#x", heard, st, b)
		}
	}
	if st, _ := formerSourceRun(t, false, true); st == StatusOK {
		t.Fatal("with formerNoSource the write still reads back")
	}
}
