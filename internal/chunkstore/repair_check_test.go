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
