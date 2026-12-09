package chunkstore

import (
	"bytes"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

const (
	invLostTruly         = "a block a member lists as lost has no good copy on another member"
	invRotRepairedOrLost = "once the scrub has passed, no member maps a block on a bad block while another member holds it whole"
)

// rotScrubPeriod is the rot run's scrub_period, short enough that the scrub passes several times in a run.
const rotScrubPeriod = core.Tick(2_000_000)

// maxRotRegions bounds the sticky bad regions a rot run draws.
const maxRotRegions = 8

// rotRun adds to the primary-change run sticky bad regions, failing reads or damaging them, over
// live blocks of PG 0's chunks on random disks at random times, with the scrub on.
type rotRun struct {
	r       *primaryRun
	rng     *core.Rand
	regions []rotRegion
	// ended is set once the run has settled and the scrub passed three times.
	ended bool
}

type rotRegion struct {
	node        int
	first, last core.LBA
}

// rotted reports whether node n's disk still has a bad block, which the log's replay would read
// as a durable record lost and fail the store: such a node is not crashed.
func (rr *rotRun) rotted(n int) bool {
	return rr != nil && slices.ContainsFunc(rr.regions, func(g rotRegion) bool {
		return g.node == n && rr.r.c.s.Node(uint32(n)).Disk(0).StickyBadLeft(g.first, g.last) > 0
	})
}

// scrubPeriod is the scrub_period the run's stores take: none without rot.
func (rr *rotRun) scrubPeriod() core.Tick {
	if rr == nil {
		return 0
	}
	return rotScrubPeriod
}

// attach joins rr to the run r and registers its invariants.
func (rr *rotRun) attach(r *primaryRun) {
	if rr == nil {
		return
	}
	rr.r, r.rot = r, rr
	r.c.inv.Register(invLostTruly, rr.lostTruly)
	r.c.inv.Register(invRotRepairedOrLost, rr.repairedOrLost)
}

// inject now and then makes a few blocks of a live extent on a random serving disk stay bad until written.
func (rr *rotRun) inject() {
	if rr == nil || len(rr.regions) >= maxRotRegions || !rr.rng.Chance(1, 250) {
		return
	}
	c := rr.r.c
	n := int(rr.rng.Below(uint64(len(c.reps))))
	if !c.s.Node(uint32(n)).Up() || !c.reps[n].Store().Serving() {
		return
	}
	ch := rr.r.chunks[rr.rng.Below(2)]
	e, ok := c.reps[n].Store().Index().Lookup(testPool, ch, uint16(rr.rng.Below(2*faultSpan/core.BlockSize)))
	if !ok || e.LBA == 0 {
		return
	}
	effect := []sim.FaultEffect{sim.FailIO, sim.DamageRead}[rr.rng.Below(2)]
	first := e.LBA + core.LBA(rr.rng.Below(uint64(e.Count)))
	last := first + core.LBA(rr.rng.Below(uint64(e.LBA)+uint64(e.Count)-uint64(first)))
	c.s.Node(uint32(n)).Disk(0).StickyBad(first, last, effect)
	rr.regions = append(rr.regions, rotRegion{n, first, last})
}

// serving is the nodes of PG 0's members up in the table whose stores serve.
func (rr *rotRun) serving() []int {
	var ns []int
	for _, m := range rr.r.members() {
		if n := rr.r.c.node(m.Disk); rr.r.running(m) && rr.r.c.reps[n].Store().Serving() {
			ns = append(ns, n)
		}
	}
	return ns
}

// good reports whether node n maps block b of ch on a readable block holding want.
func (rr *rotRun) good(n int, ch core.ChunkID, b uint16, want []byte) bool {
	c := rr.r.c
	e, ok := c.reps[n].Store().Index().Lookup(testPool, ch, b)
	at := e.BlockLBA(b)
	disk := c.s.Node(uint32(n)).Disk(0)
	return ok && at != 0 && disk.StickyBadLeft(at, at) == 0 && bytes.Equal(disk.Read(at, 1), want)
}

// bad reports whether node n maps block b of ch on a bad block, and which other member holds a
// good copy of it, -1 for none: the same bytes, which the bad copy still holds under a read's
// failure or damage, on a readable block.
func (rr *rotRun) bad(n int, ch core.ChunkID, b uint16) (bool, int) {
	disk := rr.r.c.s.Node(uint32(n)).Disk(0)
	e, ok := rr.r.c.reps[n].Store().Index().Lookup(testPool, ch, b)
	at := e.BlockLBA(b)
	if !ok || at == 0 || disk.StickyBadLeft(at, at) == 0 {
		return false, -1
	}
	want := disk.Read(at, 1)
	for _, o := range rr.serving() {
		if o != n && rr.good(o, ch, b, want) {
			return true, o
		}
	}
	return true, -1
}

// lostTruly checks that no member lists a block lost while another member holds a good copy of it.
func (rr *rotRun) lostTruly() error {
	c := rr.r.c
	for _, n := range rr.serving() {
		for _, u := range c.reps[n].Store().Unrepaired() {
			if _, o := rr.bad(n, u.Chunk, u.Block); o >= 0 {
				return fmt.Errorf("disk %d lists block %d of %v at %#x lost, and disk %d holds it whole", c.ids[n], u.Block, u.Chunk, u.Version, c.ids[o])
			}
		}
	}
	return nil
}

// repairedOrLost checks, once the run ended, that no member maps a block of its chunks on a bad
// block while another member holds a good copy of it: the scrub has read it and repaired it. A
// bad block no member holds a good copy of is lost, whether listed or not: a member answering at
// another version proves nothing.
func (rr *rotRun) repairedOrLost() error {
	if !rr.ended {
		return nil
	}
	c := rr.r.c
	for _, n := range rr.serving() {
		for _, ch := range rr.r.chunks {
			for b := range uint16(2 * faultSpan / core.BlockSize) {
				if _, o := rr.bad(n, ch, b); o >= 0 {
					return fmt.Errorf("disk %d maps block %d of %v on a bad block, and disk %d holds it whole", c.ids[n], b, ch, c.ids[o])
				}
			}
		}
	}
	return nil
}

// gone reports whether a member maps a block of ch on a bad block and no other member holds a
// good copy of it: no read of ch answers, and recovery finds no source of it.
func (rr *rotRun) gone(ch core.ChunkID) bool {
	if rr == nil {
		return false
	}
	return slices.ContainsFunc(rr.serving(), func(n int) bool {
		for b := range uint16(2 * faultSpan / core.BlockSize) {
			if bad, o := rr.bad(n, ch, b); bad && o < 0 {
				return true
			}
		}
		return false
	})
}

// settle runs the settled cluster for three scrub periods, so every bad live block is read, then
// checks the run's end.
func (rr *rotRun) settle() {
	if rr == nil {
		return
	}
	c := rr.r.c
	end := c.s.Time() + 3*rotScrubPeriod
	for c.s.Time() < end {
		rr.r.tend()
		if next := c.s.Next(); next == 0 || next > end {
			c.s.Advance(end)
			break
		}
		c.step()
	}
	rr.r.settled()
	rr.ended = true
}

// lost reports whether every chunk of chs is gone.
func (rr *rotRun) lost(chs []core.ChunkID) bool {
	return rr != nil && !slices.ContainsFunc(chs, func(ch core.ChunkID) bool { return !rr.gone(ch) })
}

// runRot runs the primary-change run of seed with sticky bad regions.
func runRot(t *testing.T, seed uint64) error {
	_, err := runPrimaryRunOn(t, seed, nil, false, 2, false, false, true, &rotRun{rng: core.NewRand(seed ^ 0x707)})
	return err
}

// Sticky bad regions, failing reads or damaging them, land on live blocks of random disks at
// random times during the primary-change run, its primary moved, members marked down and up,
// restarted, formatted again and drained, with the scrub on every 2 s; a disk with a bad block
// left is not crashed. Besides the run's own checks (every acknowledged write kept and read back,
// no member holding other bytes under a version), no member lists a block lost while another
// member holds it whole, and once the scrub has passed every bad block another member holds whole
// is repaired.
func TestRotAmongFaultsIsRepairedOrTrulyLost(t *testing.T) {
	t.Parallel()
	seeds.Run(t, 0, 10, func(seed uint64) {
		if err := runRot(t, seed); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}

// Regression (seed 110 of the rot run): a member whose copy of a block went bad asks the others,
// which list the chunk, lacking a later version of another block, and so refuse the read with
// ErrMissing though they hold the block whole: the copy stays bad for good, and while its member
// is recovery's only source the chunk never recovers.
func TestABadBlockIsRepairedFromAMemberListingItsChunk(t *testing.T) {
	t.Parallel()
	if err := runRot(t, 110); err != nil {
		t.Fatal(err)
	}
}

// A primary answers a member's read for a block with StatusUnfound while its lead holds the
// chunk unfound, which the member takes as the primary's copy being bad too: with the third
// member's copy bad, the member lists the block lost though the primary holds it whole (seed 170
// of the rot run found it).
func TestAPrimaryWithAnUnfoundChunkIsNoProofABlockIsLost(t *testing.T) {
	t.Parallel()
	const period = core.Tick(10_000_000)
	c := newRClusterWith(t, rtable(4, 2), sim.New(1, sim.DefaultSettings()), scrubbing(period))
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 2, 1, 0xaa)
	p := c.primary(pg0)
	x, _ := c.reps[p].Store().Index().Chunk(testPool, ch)
	l := &c.reps[p].leads[c.reps[p].lead(pg0)]
	l.kept = append(l.kept, keptChunk{chunk: ch, kept: x.Version, unfound: true})
	slices.SortFunc(l.kept, func(a, b keptChunk) int { return compareChunk(a.chunk, b.chunk) })
	for _, m := range []int{(p + 1) % 3, (p + 2) % 3} {
		c.rotAt(m, ch, 2, sim.DamageRead)
	}
	c.runFor(period + period/5)
	for _, m := range []int{(p + 1) % 3, (p + 2) % 3} {
		if lost := c.reps[m].Store().Unrepaired(); len(lost) > 0 {
			t.Fatalf("disk %d lists %+v lost, and the primary holds it whole", m+1, lost)
		}
	}
}

// Regression (seed 96 of the rot run): a block of a member recovery refilled fails its read, so
// its record header is unread and the member takes another's copy only under its own version, the
// chunk's, which the members that took the writes label with the write's: the copy stays bad, and
// recovery, whose only source the member is, never ends.
func TestAnUnreadableBlockOfARefilledMemberIsRepaired(t *testing.T) {
	t.Parallel()
	if err := runRot(t, 96); err != nil {
		t.Fatal(err)
	}
}

// Regression (seed 589 of the rot run): two members list a chunk left unfound, its recovery
// waiting, and one has a bad copy of a block of it the third holds whole; the scrub skipped
// listed chunks, so the copy stayed bad.
func TestTheScrubRepairsABadBlockOfAListedChunk(t *testing.T) {
	t.Parallel()
	if err := runRot(t, 589); err != nil {
		t.Fatal(err)
	}
}

// Regression (seed 414 of the rot run): a member's base fetch asks the third member, then the
// table moves to a new interval whose member order puts the one member holding the block whole
// first; the fetch's count of members tried skips it, and the member lists the block lost.
func TestABaseFetchAcrossATableChangeListsNothingItDidNotAsk(t *testing.T) {
	t.Parallel()
	if err := runRot(t, 414); err != nil {
		t.Fatal(err)
	}
}
