package chunkstore

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A member maps a write once durable, the primary once it commits: while the write waits on the
// third member, the others answer a base read with the version before it. A member whose copy of
// the newer write rots then and is scrubbed gets two good copies of another content, which prove
// nothing lost: once the write commits both members hold it whole.
func TestABlockOthersHoldAtAnotherVersionIsNotListedLost(t *testing.T) {
	t.Parallel()
	c := newRClusterWith(t, rtable(4, 2), sim.New(1, sim.DefaultSettings()), scrubbing(10_000_000))
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 0, 1, 0xaa)
	p := c.primary(pg0)
	m, o := (p+1)%3, (p+2)%3
	old := c.newest(p, ch)
	c.s.Partition(uint32(p), uint32(o), false)
	w := c.write(pg0, ch, 0, bytes.Repeat([]byte{0xbb}, core.BlockSize))
	c.runFor(100_000)
	if em, _ := c.reps[m].Store().Index().Lookup(testPool, ch, 0); em.Version == old {
		t.Fatalf("the member did not map the newer write: %+v", em)
	}
	if ep, _ := c.reps[p].Store().Index().Lookup(testPool, ch, 0); ep.Version != old {
		t.Fatalf("the primary mapped the write before it committed: %+v", ep)
	}
	c.rotAt(m, ch, 0, 0)
	c.runFor(12_000_000)
	if _, sums := c.reps[m].Store().Errors(); sums.N == 0 {
		t.Fatalf("the scrub did not read the rotten block: %+v", c.reps[m].Store().ScrubStats())
	}
	c.s.Heal(uint32(p), uint32(o))
	c.until(w)
	c.settle()
	if rp := c.reply(w); rp.Status != StatusOK {
		t.Fatalf("the write answered %+v", rp)
	}
	for _, d := range []int{p, o} {
		c.blockIs(d, ch, 0, 0xbb)
	}
	if lost := c.reps[m].Store().Unrepaired(); len(lost) != 0 {
		t.Fatalf("two members hold the block whole and the third lists it lost: %+v", lost)
	}
}

// A member that restarts holds back its PG's writes from the interval no decision has settled yet,
// unmapped until the next decision maps them, and answers a base read from the version below. When
// that older copy rots too, the member still holds the asked block whole in the write it holds
// back, so its answer proves nothing lost: the primary, whose own copy and the third member's rot,
// must not list the block lost (#215).
func TestABlockAMemberHoldsBackIsNotListedLost(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 0, 1, 0xaa)
	p := c.primary(pg0)
	m, o := (p+1)%3, (p+2)%3
	old := c.newest(m, ch)
	c.nextInterval()
	c.writeWhole(pg0, ch, 0, 1, 0xbb)
	c.s.Crash(uint32(m), func(int, int, core.LBA) bool { return false })
	c.s.Restart(uint32(m))
	c.settle()
	if em, _ := c.reps[m].Store().Index().Lookup(testPool, ch, 0); em.Version != old {
		t.Fatalf("the restarted member maps %+v, not the version before the write it holds back; serving %v err %v up %v", em, c.reps[m].Store().Serving(), c.reps[m].Store().Err(), c.s.Node(uint32(m)).Up())
	}
	for _, d := range []int{p, m, o} {
		c.rotAt(d, ch, 0, 0)
	}
	id := c.read(pg0, ch, 0, core.BlockSize, p)
	c.until(id)
	c.nextInterval()
	c.blockIs(m, ch, 0, 0xbb)
	if lost := c.reps[p].Store().Unrepaired(); len(lost) != 0 {
		t.Fatalf("disk %d holds the block whole and the primary lists it lost: %+v", m+1, lost)
	}
}

// nextInterval starts PG 0's next interval and settles its peering.
func (c *rcluster) nextInterval() {
	c.publish(c.next(func(t *Table) {
		_, e := t.entry(pg0)
		setInterval(t, pg0, e.Interval+1)
	}), true)
	c.settle()
}

// bug215-review: a write a restarted member holds back covers block 1 only; block 0, which it does
// not touch, rots on every member, so no copy of it is left. The primary's read of block 0 proves
// it lost: the held write cannot hold block 0, so the member's bad copy is its last word on it.
func TestABlockLostEverywhereIsListedWhileAMemberHoldsBackAnotherBlock(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 0, 2, 0xaa)
	p := c.primary(pg0)
	m, o := (p+1)%3, (p+2)%3
	old := c.newest(m, ch)
	c.nextInterval()
	c.writeWhole(pg0, ch, 1, 1, 0xbb)
	c.s.Crash(uint32(m), func(int, int, core.LBA) bool { return false })
	c.s.Restart(uint32(m))
	c.settle()
	if em, _ := c.reps[m].Store().Index().Lookup(testPool, ch, 1); em.Version != old {
		t.Fatalf("the restarted member maps %+v, not the version before the write it holds back", em)
	}
	for _, d := range []int{p, m, o} {
		c.rotAt(d, ch, 0, 0)
	}
	id := c.read(pg0, ch, 0, core.BlockSize, p)
	c.until(id)
	c.settle()
	if lost := c.reps[p].Store().Unrepaired(); len(lost) != 1 {
		t.Fatalf("block 0 is bad on every member and the primary lists %+v lost", lost)
	}
}

// bug215-review: the primary maps a write once it commits. A member scrubs its rotten copy of the
// write and asks the primary first; the primary's base read of its older, rotten copy is issued
// while the write is pending there, and completes after the write committed and was mapped. The
// primary then holds the asked block whole, yet answers unfound from the older copy.
func TestABlockThePrimaryMapsDuringItsBaseReadIsNotListedLost(t *testing.T) {
	t.Parallel()
	c := newRClusterWith(t, rtable(4, 2), sim.New(1, sim.DefaultSettings()), scrubbing(10_000_000))
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 0, 1, 0xaa)
	p := c.primary(pg0)
	a, m := (p+1)%3, (p+2)%3
	old := c.newest(p, ch)
	c.s.Partition(uint32(p), uint32(m), false)
	w := c.write(pg0, ch, 0, bytes.Repeat([]byte{0xbb}, core.BlockSize))
	c.runFor(100_000)
	if ea, _ := c.reps[a].Store().Index().Lookup(testPool, ch, 0); ea.Version == old {
		t.Fatalf("the member did not map the write: %+v", ea)
	}
	if ep, _ := c.reps[p].Store().Index().Lookup(testPool, ch, 0); ep.Version != old {
		t.Fatalf("the primary mapped the write before it committed: %+v", ep)
	}
	c.rotAt(p, ch, 0, 0)
	c.rotAt(a, ch, 0, 0)
	c.s.Node(uint32(p)).Disk(0).Hang(true)
	// The primary answers the member only while its leases still run, less than 3 s from the cut, so the scrub is due now.
	c.call(a, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
		r.st.scrub.credit = 0
		r.OnEvent(ctx, &core.Event{Kind: core.EvTimer, Timer: ScrubTimer}, out)
	})
	c.runFor(100_000)
	if len(c.reps[a].bases) == 0 {
		t.Fatalf("the member's scrub asked nobody: %+v", c.reps[a].Store().ScrubStats())
	}
	c.s.Heal(uint32(p), uint32(m))
	c.until(w)
	if rp := c.reply(w); rp.Status != StatusOK {
		t.Fatalf("the write answered %+v", rp)
	}
	if ep, _ := c.reps[p].Store().Index().Lookup(testPool, ch, 0); ep.Version == old {
		t.Fatalf("the primary did not map the committed write: %+v", ep)
	}
	c.rotAt(m, ch, 0, 0)
	c.s.Node(uint32(p)).Disk(0).Hang(false)
	c.settle()
	c.blockIs(p, ch, 0, 0xbb)
	if lost := c.reps[a].Store().Unrepaired(); len(lost) != 0 {
		t.Fatalf("the primary holds the block whole and the member lists it lost: %+v", lost)
	}
}

// A member maps a write the others lack, and every mapped copy of the block rots before the next
// decision drops that write: no member can give the block the decision keeps, so reads fail and
// the members list it lost. The member's restart replays its log without the dropped write and
// maps its older copy, whole; the interval that follows serves the block again, and the next scrub
// repairs the others and clears their lists (#236).
func TestABlockListedLostIsRepairedOnceARestartMapsAnOlderCopy(t *testing.T) {
	t.Parallel()
	const period = core.Tick(10_000_000)
	c := newRClusterWith(t, rtable(4, 2), sim.New(1, sim.DefaultSettings()), scrubbing(period))
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 0, 1, 0xaa)
	p := c.primary(pg0)
	m, o := (p+1)%3, (p+2)%3
	kept := c.newest(m, ch)
	c.s.Partition(uint32(p), uint32(o), false)
	c.write(pg0, ch, 0, bytes.Repeat([]byte{0xbb}, core.BlockSize))
	c.runFor(100_000)
	if em, _ := c.reps[m].Store().Index().Lookup(testPool, ch, 0); em.Version == kept {
		t.Fatalf("the member did not map the write: %+v", em)
	}
	for _, d := range []int{p, m, o} {
		c.rotAt(d, ch, 0, 0)
	}
	c.s.Heal(uint32(p), uint32(o))
	c.nextInterval()
	c.runFor(period + period/5)
	for _, d := range []int{p, o} {
		if lost := c.reps[d].Store().Unrepaired(); len(lost) != 1 {
			t.Fatalf("every member maps the block on a bad copy, and disk %d lists %+v lost", d+1, lost)
		}
	}
	id := c.read(pg0, ch, 0, core.BlockSize, p)
	c.until(id)
	if rp := c.reply(id); rp.Status == StatusOK {
		t.Fatalf("a read of a block bad on every copy answered %+v", rp)
	}
	c.s.Crash(uint32(m), func(int, int, core.LBA) bool { return false })
	c.s.Restart(uint32(m))
	c.settle()
	c.nextInterval()
	c.runFor(period + period/5)
	for _, d := range []int{p, m, o} {
		c.blockIs(d, ch, 0, 0xaa)
		if lost := c.reps[d].Store().Unrepaired(); len(lost) != 0 {
			t.Fatalf("every member holds the block whole, and disk %d lists %+v lost", d+1, lost)
		}
	}
	if got := c.readNow(pg0, ch, 0, core.BlockSize); got[0] != 0xaa {
		t.Fatalf("the read answers %#x, want the acknowledged 0xaa", got[0])
	}
}
