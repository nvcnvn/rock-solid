package chunkstore

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

const strandSeeds = 20

// strandedChunk is a chunk whose acknowledged write X sits under Y, a write never acknowledged, on the primary and the new member, with a primary that restarted or moved since Y.
type strandedChunk struct {
	*soleRun
	ch                      core.ChunkID
	x                       uint64
	primary, leaving, added uint32
}

// plantAll sets a plant on every replica and on those a restart builds.
func plantAll(c *rcluster, set func(*replicaPlants)) {
	set(&c.replicaPlants)
	for n := range c.reps {
		set(&c.reps[n].plant)
	}
}

// seededSoleRun is newSoleRun over the scheduler of seed.
func seededSoleRun(t *testing.T, seed uint64, replicas, disks int) *soleRun {
	geo, err := disklog.GeometryFor(diskBytes)
	if err != nil {
		t.Fatal(err)
	}
	return seededSoleRunOn(t, seed, replicas, disks, sim.DefaultSettings(), geo, nil)
}

// seededSoleRunOn is seededSoleRun under set, on disks cut as geo, each store's configuration changed by edit if set.
func seededSoleRunOn(t *testing.T, seed uint64, replicas, disks int, set sim.Settings, geo disklog.Geometry, edit func(*Config)) *soleRun {
	a := &authority{pool: Pool{Replicas: replicas, MinLive: 2, FailureDomain: DomainNode, MaxPerDomain: 1, Locality: LocalitySpread, Overcommit: true, WriteLimit: 90, PGCount: 1},
		down: map[uint32]core.Tick{}, drain: map[uint32]bool{}}
	for n := range disks {
		if _, err := a.rec.Report(uint32(n), 0, 0x5eed+uint64(n), ""); err != nil {
			t.Fatal(err)
		}
	}
	var empty Table
	tbl, _, _ := Next(&empty, &Inputs{Pools: a.pools(), plant: placementPlants{pickOrder: true}})
	sized := cloneTable(tbl)
	_, e := tbl.entry(pg0)
	for d := uint32(1); d <= uint32(disks); d++ {
		if !slices.ContainsFunc(e.Members, func(m Member) bool { return m.Disk == d }) {
			sized.Pools[0].PGs = append(sized.Pools[0].PGs, PGEntry{Members: []Member{{Disk: d}}, Interval: 1})
		}
	}
	c := newRClusterOnDisks(t, sized, sim.New(seed, set), edit, geo)
	if len(sized.Pools[0].PGs) > 1 {
		next := cloneTable(tbl)
		next.Epoch = sized.Epoch + 1
		c.publish(next, true)
	}
	return &soleRun{c: c, a: a, isolated: map[uint32]bool{}}
}

// strandedMove is a rep2 PG draining a member to a third disk, no disk lost, after yPastTheLeaving: Y's send to the leaving member dies with the primary, as the table removing that member commits.
func strandedMove(t *testing.T, seed uint64, yOff uint32, plant func(*replicaPlants)) *strandedChunk {
	r := seededSoleRun(t, seed, 2, 3)
	s := yPastTheLeaving(t, r, yOff, plant)
	restartPastTheMove(t, r)
	return s
}

// restartPastTheMove crashes the primary, publishes the table that removes the leaving member, and restarts the primary, whose replay gates Y until its next decision.
func restartPastTheMove(t *testing.T, r *soleRun) {
	c := r.c
	ms := r.members()
	primary, leaving := ms[0].Disk, ms[1].Disk
	p, l := uint32(c.node(primary)), uint32(c.node(leaving))
	c.s.CrashRandom(p)
	r.isolated[primary] = true
	r.publish()
	if ms := r.members(); slices.ContainsFunc(ms, func(m Member) bool { return m.Disk == leaving }) {
		t.Fatalf("no removal: members %v", ms)
	}
	c.s.Heal(p, l)
	c.s.Restart(p)
	delete(r.isolated, primary)
	r.tick(10_000_000)
}

// movedPrimary is the model's NoStranded counterexample on real placement, as neg-keep-past-member has it: after yPastTheLeaving one table removes the leaving member and puts the new one, which holds Y logged, first. Its peering reaches the leaving member through a past interval. That member lacks Y, which every up member holds, so peering keeps Y; under plant it vetoes Y instead, and each member lists the chunk.
func movedPrimary(t *testing.T, r *soleRun, yOff uint32, plant func(*replicaPlants)) *strandedChunk {
	return movedPrimaryHearing(t, r, yOff, plant, true)
}

// movedPrimaryHearing is movedPrimary, the decision made after the removed disk's answer if heard, else before it: cut off from
// the old primary as the table moves it, the removed disk waits out the lease it granted it before it answers.
func movedPrimaryHearing(t *testing.T, r *soleRun, yOff uint32, plant func(*replicaPlants), heard bool) *strandedChunk {
	s := yPastTheLeaving(t, r, yOff, plant)
	c := s.c
	p, l, n := uint32(c.node(s.primary)), uint32(c.node(s.leaving)), uint32(c.node(s.added))
	if heard {
		c.s.Heal(p, l)
	}
	s.a.edits = append(s.a.edits, Edit{PG: pg0, Disks: []uint32{s.added, s.primary}})
	s.publish()
	if ms := s.members(); len(ms) != 2 || ms[0].Disk != s.added {
		t.Fatalf("no move of the primary: members %v", ms)
	}
	if heard {
		c.s.Queue(p, n, 50_000)
	}
	c.runFor(200_000)
	c.s.Queue(p, n, 0)
	c.s.Heal(p, l)
	s.tick(10_000_000)
	return s
}

// yPastTheLeaving writes X, drains a member of a rep2 PG to a third disk until the interval is recovered, and writes Y with the primary cut off from the leaving member.
func yPastTheLeaving(t *testing.T, r *soleRun, yOff uint32, plant func(*replicaPlants)) *strandedChunk {
	c := r.c
	plantAll(c, plant)
	s := &strandedChunk{soleRun: r, ch: chunkIn(pg0, 1, 0)}
	id := c.write(pg0, s.ch, 0, bytes.Repeat([]byte{0x11}, core.BlockSize))
	c.until(id)
	s.x = c.reply(id).Version
	c.settle()
	ms := r.members()
	s.primary, s.leaving = ms[0].Disk, ms[1].Disk
	r.a.moves = true
	r.a.drain[s.leaving] = true
	r.publish()
	if ms = r.members(); len(ms) != 3 {
		t.Fatalf("no move: members %v", ms)
	}
	s.added = ms[2].Disk
	c.untilActive()
	c.settle()
	_, e := c.table.entry(pg0)
	if !slices.ContainsFunc(c.recovered, func(f PGReport) bool { return f.Interval == e.Interval }) {
		t.Fatalf("interval %d not reported recovered: %+v", e.Interval, c.recovered)
	}
	c.s.Partition(uint32(c.node(s.primary)), uint32(c.node(s.leaving)), true)
	c.write(pg0, s.ch, yOff, bytes.Repeat([]byte{0x22}, core.BlockSize))
	c.runFor(5_000)
	return s
}

// disk is what the store of disk holds of the chunk, by its index.
func (s *strandedChunk) disk(d uint32) Chunk { return s.c.listed(s.c.node(d), s.ch) }

func noPlant(*replicaPlants) {}

// keepPastMember leaves the moved chunk unfound: the removed disk vetoes Y, the old primary, Y's image, is listed, and
// the removed disk, holding X clean, is no source.
func keepPastMember(p *replicaPlants) {
	p.keepPastMember, p.listImageHolder, p.formerNoSource = true, true, true
}

// X was acknowledged, no disk was lost: after the primary restarts or moves, on every seed the members hold the chunk clean, and X reads. The removed disk's copy is not needed.
func TestAnAcknowledgedWriteReadsAfterAMove(t *testing.T) {
	t.Parallel()
	shapes := []func(seed uint64, yOff uint32) *strandedChunk{
		func(seed uint64, yOff uint32) *strandedChunk { return strandedMove(t, seed, yOff, noPlant) },
		func(seed uint64, yOff uint32) *strandedChunk {
			return movedPrimary(t, seededSoleRun(t, seed, 2, 3), yOff, noPlant)
		},
		func(seed uint64, yOff uint32) *strandedChunk {
			return movedPrimaryHearing(t, seededSoleRun(t, seed, 2, 3), yOff, noPlant, false)
		},
	}
	for seed := uint64(1); seed <= strandSeeds; seed++ {
		for _, yOff := range []uint32{core.BlockSize, 0} {
			for i, shape := range shapes {
				s := shape(seed, yOff)
				rp, got := s.read(s.ch)
				if rp.Status != StatusOK {
					t.Fatalf("shape %d, seed %d: acknowledged X read %+v, members %v", i, seed, rp, s.members())
				}
				want := byte(0x11)
				if yOff == 0 {
					want = 0x22
				}
				if got[0] != want {
					t.Fatalf("shape %d, seed %d: read %#x", i, seed, got[0])
				}
				for _, d := range []uint32{s.primary, s.added} {
					if x := s.disk(d); x.ListedIn != 0 {
						t.Fatalf("shape %d, seed %d: disk %d holds %+v", i, seed, d, x)
					}
				}
			}
		}
	}
}

// A chunk with no source that nothing calls unfound breaks the source invariant.
func TestNeverUnfoundBreaksTheSourceInvariant(t *testing.T) {
	t.Parallel()
	r := seededSoleRun(t, 1, 2, 3)
	r.c.planted = true
	watchEpochs(r.c, nil)
	movedPrimary(t, r, core.BlockSize, func(p *replicaPlants) {
		p.keepPastMember, p.listImageHolder, p.neverUnfound, p.formerNoSource = true, true, true, true
	})
	if r.c.found == nil || !strings.Contains(r.c.found.Error(), invHasSource) {
		t.Fatalf("found %v", r.c.found)
	}
}

// Without the restart too: the primary still holds Y gated, peering hears the removed disk, and every up member holding Y keeps it. The new member's replies are held back so that the removed disk's reply comes first, as a restart's wait lets it.
func TestAPrimaryThatDidNotRestartRecoversTheMove(t *testing.T) {
	t.Parallel()
	r := seededSoleRun(t, 1, 2, 3)
	c := r.c
	ch := chunkIn(pg0, 1, 0)
	id := c.write(pg0, ch, 0, bytes.Repeat([]byte{0x11}, core.BlockSize))
	c.until(id)
	x := c.reply(id).Version
	c.settle()
	ms := r.members()
	primary, leaving := ms[0].Disk, ms[1].Disk
	r.a.moves = true
	r.a.drain[leaving] = true
	r.publish()
	added := r.members()[2].Disk
	c.untilActive()
	c.settle()

	p, l, n := uint32(c.node(primary)), uint32(c.node(leaving)), uint32(c.node(added))
	c.s.Partition(p, l, true)
	c.write(pg0, ch, core.BlockSize, bytes.Repeat([]byte{0x22}, core.BlockSize))
	c.runFor(5_000)
	c.s.Heal(p, l)
	c.s.Queue(n, p, 50_000)
	r.publish()
	r.tick(10_000_000)
	if rp, got := r.read(ch); rp.Status != StatusOK || rp.Version <= x || got[0] != 0x11 {
		t.Fatalf("X read %+v, %#x, members %v", rp, got, r.members())
	}
	for _, d := range []uint32{primary, added} {
		if got := c.listed(c.node(d), ch); got.ListedIn != 0 {
			t.Fatalf("disk %d still lists the chunk: %+v", d, got)
		}
	}
}

// An operator's edit naming the removed disk heals an unfound chunk: the disk is a clean source of X, and Y is gone.
func TestAnEditNamingTheRemovedDiskHealsAnUnfoundChunk(t *testing.T) {
	t.Parallel()
	for _, yOff := range []uint32{core.BlockSize, 0} {
		s := movedPrimary(t, seededSoleRun(t, 1, 2, 3), yOff, keepPastMember)
		s.a.edits = append(s.a.edits, Edit{PG: pg0, Disks: []uint32{s.primary, s.leaving}})
		s.tick(10_000_000)
		if rp, got := s.read(s.ch); rp.Status != StatusOK || rp.Version != s.x || got[0] != 0x11 {
			t.Fatalf("X read %+v, %#x, members %v", rp, got, s.members())
		}
	}
}

// No write lands on an unfound chunk, whole-block or partial, so the removed disk still heals it.
func TestAWriteOnAnUnfoundChunkKeepsTheWayBack(t *testing.T) {
	t.Parallel()
	s := movedPrimary(t, seededSoleRun(t, 1, 2, 3), core.BlockSize, keepPastMember)
	c := s.c
	for _, w := range []core.RequestID{
		c.write(pg0, s.ch, 10, []byte{0x33}),
		c.write(pg0, s.ch, 2*core.BlockSize, bytes.Repeat([]byte{0x44}, core.BlockSize)),
	} {
		if rp, ok := s.answered(w, 5_000_000); !ok || rp.Status != StatusUnfound {
			t.Fatalf("write answered %+v, %v", rp, ok)
		}
	}
	s.a.edits = append(s.a.edits, Edit{PG: pg0, Disks: []uint32{s.primary, s.leaving}})
	s.tick(10_000_000)
	if rp, got := s.read(s.ch); rp.Status != StatusOK || rp.Version != s.x || got[0] != 0x11 {
		t.Fatalf("X read %+v, %#x, members %v", rp, got, s.members())
	}
}

// With writeOnUnfound a whole-block write to the unfound chunk is not answered unfound: the primary lists the chunk, so the write waits for recovery, which has no source, and its client never hears.
func TestWriteOnUnfoundHoldsAWriteForEver(t *testing.T) {
	t.Parallel()
	s := movedPrimary(t, seededSoleRun(t, 1, 2, 3), core.BlockSize, func(p *replicaPlants) {
		p.keepPastMember, p.listImageHolder, p.writeOnUnfound, p.formerNoSource = true, true, true, true
	})
	c := s.c
	z := c.write(pg0, s.ch, 2*core.BlockSize, bytes.Repeat([]byte{0x44}, core.BlockSize))
	if rp, ok := s.answered(z, 60_000_000); ok {
		t.Fatalf("a whole-block write answered %+v", rp)
	}
	if l := &c.reps[c.node(s.added)].leads[0]; !l.isUnfound(s.ch) || len(l.held) != 1 {
		t.Fatalf("lead %+v", l)
	}
}

// recoveringLister has a disk come back and list a chunk on a rep3 PG, and before recovery reaches it Y lands on the other two, not on it, and the primary restarts. noRecovery stands in for recovery that has not reached the chunk.
func recoveringLister(t *testing.T, r *soleRun, plant func(*replicaPlants)) (ch core.ChunkID, x uint64, a, b, d uint32) {
	ch, x, a, b, d = yPastTheLister(t, r, plant)
	c := r.c
	an, dn := uint32(c.node(a)), uint32(c.node(d))
	c.s.CrashRandom(an)
	c.s.Heal(an, dn)
	c.s.Restart(an)
	r.tick(20_000_000)
	return ch, x, a, b, d
}

// rotatedLister is recoveringLister with the primary handing its place to the other holder of Y in place of a restart, as neg-lister-vetoes has it.
func rotatedLister(t *testing.T, r *soleRun, plant func(*replicaPlants)) (ch core.ChunkID, x uint64, a, b, d uint32) {
	ch, x, a, b, d = yPastTheLister(t, r, plant)
	c := r.c
	r.a.edits = append(r.a.edits, Edit{PG: pg0, Disks: []uint32{b, a, d}})
	r.publish()
	if ms := r.members(); ms[0].Disk != b {
		t.Fatalf("no rotation: members %v", ms)
	}
	c.s.Heal(uint32(c.node(a)), uint32(c.node(d)))
	r.tick(20_000_000)
	return ch, x, a, b, d
}

// yPastTheLister has a disk come back and list a chunk on a rep3 PG, and before recovery reaches it Y lands on the other two, not on it,
// under writeOnLister, as the hold on its list stops Y otherwise.
func yPastTheLister(t *testing.T, r *soleRun, plant func(*replicaPlants)) (ch core.ChunkID, x uint64, a, b, d uint32) {
	c := r.c
	plantAll(c, plant)
	ch = chunkIn(pg0, 1, 0)
	c.until(c.write(pg0, ch, 0, bytes.Repeat([]byte{0x11}, core.BlockSize)))
	c.settle()
	ms := r.members()
	a, b, d = ms[0].Disk, ms[1].Disk, ms[2].Disk
	r.lose(d)
	r.publish()
	c.untilActive()
	c.settle()
	id := c.write(pg0, ch, 0, bytes.Repeat([]byte{0x33}, core.BlockSize))
	c.until(id)
	x = c.reply(id).Version
	c.settle()
	plantAll(c, func(p *replicaPlants) { p.noRecovery = true })
	r.back(d)
	r.publish()
	c.untilActive()
	c.settle()
	if got := c.listed(c.node(d), ch); got.Listed != x || got.ListedIn == 0 {
		t.Fatalf("returned disk holds %+v", got)
	}

	plantAll(c, func(p *replicaPlants) { p.writeOnLister = true })
	c.s.Partition(uint32(c.node(a)), uint32(c.node(d)), true)
	c.write(pg0, ch, core.BlockSize, bytes.Repeat([]byte{0x22}, core.BlockSize))
	c.runFor(5_000)
	return ch, x, a, b, d
}

// The disk that lacks Y lists the chunk, so it is no source and has no veto: after a restart or a rotation the other two hold Y clean, X reads, and recovery brings the third once it runs.
func TestALeadChangeDuringRecoveryKeepsASource(t *testing.T) {
	t.Parallel()
	for i, shape := range []func(*testing.T, *soleRun, func(*replicaPlants)) (core.ChunkID, uint64, uint32, uint32, uint32){recoveringLister, rotatedLister} {
		r := seededSoleRun(t, 1, 3, 3)
		c := r.c
		ch, x, a, b, d := shape(t, r, noPlant)
		for _, m := range []uint32{a, b} {
			if got := c.listed(c.node(m), ch); got.ListedIn != 0 || got.Whole <= x {
				t.Fatalf("shape %d: disk %d holds %+v", i, m, got)
			}
		}
		if rp, got := r.read(ch); rp.Status != StatusOK || got[0] != 0x33 {
			t.Fatalf("shape %d: read %+v, %#x", i, rp, got[0])
		}
		plantAll(c, func(p *replicaPlants) { p.noRecovery = false })
		r.tick(20_000_000)
		if got := c.listed(c.node(d), ch); got.ListedIn != 0 {
			t.Fatalf("shape %d: disk %d holds %+v", i, d, got)
		}
	}
}

// tornMember has a member of a rep3 PG crash with part of Y, a whole-chunk write the third member never gets, durable and its last record lost. A peering without the member drops Y, and the member, restarted while cut off, comes back reporting X whole and Y logged. It returns the chunk, X's version and the member's node.
func tornMember(t *testing.T, seed uint64, plant func(*rcluster)) (*soleRun, core.ChunkID, uint64, int) {
	r := seededSoleRun(t, seed, 3, 3)
	c := r.c
	plant(c)
	ch := chunkIn(pg0, 1, 0)
	id := c.write(pg0, ch, 0, bytes.Repeat([]byte{0x11}, 128*core.BlockSize))
	c.until(id)
	x := c.reply(id).Version
	c.settle()
	ms := r.members()
	p, m, o := c.node(ms[0].Disk), c.node(ms[1].Disk), c.node(ms[2].Disk)
	c.s.Partition(uint32(p), uint32(o), true)
	c.write(pg0, ch, 0, bytes.Repeat([]byte{0x22}, 128*core.BlockSize))
	for !holdsInPart(c.reps[m].Store(), ch, x) {
		if !c.step() {
			t.Fatal("the member never held Y in part")
		}
	}
	c.s.Crash(uint32(m), func(int, int, core.LBA) bool { return false })
	r.lose(ms[1].Disk)
	r.publish()
	c.s.Heal(uint32(p), uint32(o))
	c.untilActive()
	c.settle()
	r.back(ms[1].Disk)
	r.tick(20_000_000)
	return r, ch, x, m
}

// holdsInPart reports whether s has a version of ch above v with some of its data records durable and not its last.
func holdsInPart(s *Store, ch core.ChunkID, v uint64) bool {
	ci, ok := s.chunkOf[PoolChunk{testPool, ch}]
	if !ok {
		return false
	}
	for _, oi := range s.chunks[ci].pending {
		if o := &s.ops[oi]; o.version > v {
			last := false
			for _, it := range o.items {
				last = last || it.state == itemDurable && it.entry.Last
			}
			return o.holdsVersion() && !last
		}
	}
	return false
}

// A member that holds the kept version whole and a later one in part is left off the list and drops the part: on every
// seed it maps X.
func TestAMemberHoldingAVersionInPartIsLeftOff(t *testing.T) {
	t.Parallel()
	for seed := uint64(1); seed <= strandSeeds; seed++ {
		r, ch, x, m := tornMember(t, seed, func(*rcluster) {})
		if got := r.c.listed(m, ch); got.ListedIn != 0 || got.Version != x {
			t.Fatalf("seed %d: the member holds %+v, X %#x", seed, got, x)
		}
		for b := range uint16(128) {
			if got := r.c.diskBlock(m, ch, b)[0]; got != 0x11 {
				t.Fatalf("seed %d: block %d reads %#x, members %v", seed, b, got, r.members())
			}
		}
	}
}

// With settleTorn the member left off the list settles at its newest ordered version, and on every seed it maps the
// part of Y it holds, which peering dropped.
func TestSettleTornMapsADroppedVersion(t *testing.T) {
	t.Parallel()
	for seed := uint64(1); seed <= strandSeeds; seed++ {
		r, ch, _, m := tornMember(t, seed, func(c *rcluster) { c.storePlants.settleTorn = true })
		mapsY := false
		for b := range uint16(128) {
			mapsY = mapsY || r.c.diskBlock(m, ch, b)[0] == 0x22
		}
		if !mapsY {
			t.Fatalf("seed %d: the member maps none of Y", seed)
		}
	}
}

// tornMemberMoved has a member of a rep3 PG crash with part of Y, a whole-chunk write the other two hold whole, and,
// while it restarts, an edit move the primary to the third member: the new primary's peering hears the member report X
// whole and Y logged, as the primary-change runs did once the primary they moved stayed up. It returns the run, the
// chunk, the torn member's disk and the new primary's.
func tornMemberMoved(t *testing.T, seed uint64, plant func(*replicaPlants)) (*soleRun, core.ChunkID, uint32, uint32) {
	r := seededSoleRun(t, seed, 3, 3)
	c := r.c
	plantAll(c, plant)
	ch := chunkIn(pg0, 1, 0)
	c.until(c.write(pg0, ch, 0, bytes.Repeat([]byte{0x11}, 128*core.BlockSize)))
	c.settle()
	ms := r.members()
	a, b, d := ms[0].Disk, ms[1].Disk, ms[2].Disk
	m := c.node(b)
	x := c.listed(m, ch).Whole
	c.write(pg0, ch, 0, bytes.Repeat([]byte{0x22}, 128*core.BlockSize))
	for !holdsInPart(c.reps[m].Store(), ch, x) {
		if !c.step() {
			t.Fatal("the member never held Y in part")
		}
	}
	c.s.Crash(uint32(m), func(int, int, core.LBA) bool { return false })
	r.isolated[b] = true
	for _, o := range []uint32{a, d} {
		for end := c.s.Time() + 1_000_000; max(c.listed(c.node(o), ch).Whole, gatedWhole(c.reps[c.node(o)].Store(), PoolChunk{testPool, ch})) <= x; {
			if c.s.Time() > end || !c.step() {
				t.Fatalf("disk %d never held Y whole", o)
			}
		}
	}
	r.a.edits = append(r.a.edits, Edit{PG: pg0, Disks: []uint32{d, a, b}})
	r.publish()
	for !c.s.Node(uint32(m)).Up() && c.step() {
	}
	delete(r.isolated, b)
	tbl := c.table
	c.call(m, func(ctx *core.Context, rep *Replica, out *ReplicaOutput) { rep.SetTable(ctx, tbl, out) })
	r.tick(20_000_000)
	return r, ch, b, d
}

// A member holding a version in part is no source of what it holds, so it has no say: the new primary keeps Y, which it
// holds clean, reads it, and recovery rewrites the torn member.
func TestAMemberHoldingAVersionInPartDoesNotVetoIt(t *testing.T) {
	t.Parallel()
	r, ch, torn, b := tornMemberMoved(t, 1, func(*replicaPlants) {})
	c := r.c
	if rp, got := r.read(ch); rp.Status != StatusOK || got[0] != 0x22 {
		t.Fatalf("read %+v, %v", rp, got)
	}
	if got, want := c.listed(c.node(torn), ch), c.listed(c.node(b), ch); got.ListedIn != 0 || got.Whole != want.Whole {
		t.Fatalf("the torn member holds %+v, the new primary %+v", got, want)
	}
}

// tornPastTheMove moves the primary of a rep2 PG to a third disk, and once that disk is recovered writes Y, which the
// primary logs whole and the other two in part before they crash. The next table removes the old primary, so only a
// disk the PG left holds Y whole. It returns the chunk and X's version.
func tornPastTheMove(t *testing.T, r *soleRun, plant func(*replicaPlants)) (core.ChunkID, uint64) {
	c := r.c
	plantAll(c, plant)
	ch := chunkIn(pg0, 1, 0)
	id := c.write(pg0, ch, 0, bytes.Repeat([]byte{0x11}, 128*core.BlockSize))
	c.until(id)
	x := c.reply(id).Version
	c.settle()
	old := r.members()[0].Disk
	r.a.moves = true
	r.a.drain[old] = true
	r.publish()
	c.untilActive()
	c.settle()
	ms := r.members()
	if len(ms) != 3 || ms[0].Disk != old {
		t.Fatalf("no move of the primary: members %v", ms)
	}
	y := c.write(pg0, ch, 0, bytes.Repeat([]byte{0x22}, 128*core.BlockSize))
	until := func(what string, done func() bool) {
		for end := c.s.Time() + 1_000_000; !done(); {
			if c.s.Time() > end || !c.step() {
				t.Fatalf("never: %s", what)
			}
		}
	}
	torn := ms[1:]
	until("each other member crashed holding Y in part", func() bool {
		torn = slices.DeleteFunc(slices.Clone(torn), func(m Member) bool {
			n := c.node(m.Disk)
			if !holdsInPart(c.reps[n].Store(), ch, x) {
				return false
			}
			c.s.Crash(uint32(n), func(int, int, core.LBA) bool { return false })
			r.isolated[m.Disk] = true
			return true
		})
		return len(torn) == 0
	})
	until("the primary holds Y whole", func() bool {
		return gatedWhole(c.reps[c.node(old)].Store(), PoolChunk{testPool, ch}) > x
	})
	r.a.edits = append(r.a.edits, Edit{PG: pg0, Disks: []uint32{ms[1].Disk, ms[2].Disk}})
	r.publish()
	if now := r.members(); len(now) != 2 || slices.ContainsFunc(now, func(m Member) bool { return m.Disk == old }) {
		t.Fatalf("no removal: members %v", now)
	}
	for _, m := range ms[1:] {
		n := c.node(m.Disk)
		until("the crashed member is up", c.s.Node(uint32(n)).Up)
		delete(r.isolated, m.Disk)
		// A node back from a cut fetches the table it missed.
		tbl := c.table
		c.call(n, func(ctx *core.Context, rep *Replica, out *ReplicaOutput) { rep.SetTable(ctx, tbl, out) })
	}
	r.tick(20_000_000)
	if rp, ok := r.answered(y, 1); ok && rp.Status == StatusOK {
		t.Fatalf("Y answered %+v", rp)
	}
	return ch, x
}

// Each member left holds Y in part and X whole, and only the disk the PG left holds Y whole: the chunk still serves, X
// or the whole of Y, which nobody acknowledged.
func TestAWriteOnlyARemovedDiskHoldsWholeLeavesTheChunkServed(t *testing.T) {
	t.Parallel()
	r := seededSoleRun(t, 2, 2, 3)
	ch, x := tornPastTheMove(t, r, noPlant)
	rp, got := r.readLen(ch, 128*core.BlockSize)
	wrote := byte(0x11)
	if rp.Version > x {
		wrote = 0x22
	}
	if rp.Status != StatusOK || rp.Version < x || !bytes.Equal(got, bytes.Repeat([]byte{wrote}, 128*core.BlockSize)) {
		t.Fatalf("read %+v, bytes %x, X %#x", rp, slices.Compact(slices.Clone(got)), x)
	}
}

// With giveWayUnclean the torn members have no say, so peering keeps Y with no source: the chunk is unfound and X is
// not read, though both members hold it whole. formerNoSource keeps recovery off the disk the PG left, which would serve Y.
func TestGiveWayUncleanLeavesAnAcknowledgedWriteUnfound(t *testing.T) {
	t.Parallel()
	r := seededSoleRun(t, 2, 2, 3)
	ch, x := tornPastTheMove(t, r, func(p *replicaPlants) { p.formerNoSource, p.giveWayUnclean = true, true })
	if rp, _ := r.read(ch); rp.Status != StatusUnfound {
		t.Fatalf("read %+v, X %#x", rp, x)
	}
}

// tornSoleHolder has primary a of a rep3 PG, b down and c cut off from it, log X2 whole and part of Y, neither
// reaching c, and crash: the next interval, led by b with c down, reaches a alone of X2's interval, so keeps X2,
// which only a holds, under the part of Y its replay gated. It returns the chunk, a's node and X2's version.
func tornSoleHolder(t *testing.T, r *soleRun, plant func(*replicaPlants)) (core.ChunkID, int, uint64) {
	c := r.c
	plantAll(c, plant)
	ch := chunkIn(pg0, 1, 0)
	c.until(c.write(pg0, ch, 0, bytes.Repeat([]byte{0x11}, 128*core.BlockSize)))
	c.settle()
	ms := r.members()
	a, b, d := ms[0].Disk, ms[1].Disk, ms[2].Disk
	r.lose(b)
	r.publish()
	c.untilActive()
	pa := c.node(a)
	c.s.Partition(uint32(pa), uint32(c.node(d)), true)
	x := c.listed(pa, ch).Whole
	c.write(pg0, ch, 0, bytes.Repeat([]byte{0x22}, 128*core.BlockSize))
	for gatedWhole(c.reps[pa].Store(), PoolChunk{testPool, ch}) <= x {
		if !c.step() {
			t.Fatal("the primary never held X2 whole")
		}
	}
	x2 := gatedWhole(c.reps[pa].Store(), PoolChunk{testPool, ch})
	c.write(pg0, ch, 0, bytes.Repeat([]byte{0x33}, 128*core.BlockSize))
	for !holdsInPart(c.reps[pa].Store(), ch, x2) {
		if !c.step() {
			t.Fatal("the primary never held Y in part")
		}
	}
	c.s.Crash(uint32(pa), func(int, int, core.LBA) bool { return false })
	r.lose(d)
	r.back(b)
	r.isolated[a] = true
	r.a.edits = append(r.a.edits, Edit{PG: pg0, Disks: []uint32{b, a, d}})
	r.publish()
	for !c.s.Node(uint32(pa)).Up() && c.step() {
	}
	delete(r.isolated, a)
	tbl := c.table
	c.call(pa, func(ctx *core.Context, rep *Replica, out *ReplicaOutput) { rep.SetTable(ctx, tbl, out) })
	r.tick(20_000_000)
	return ch, pa, x2
}

// A member holding the kept version whole and a later one in part, which replay gated, is left off the list and is
// that version's source: the decision drops the part. Listing it left X2 unfound with every disk up (seed 15439 of
// TestPeeringKeepsAcknowledgedWritesAcrossPrimaries), and it maps X2 across a restart.
func TestATornMemberHoldingTheKeptVersionIsItsSource(t *testing.T) {
	t.Parallel()
	for seed := uint64(1); seed <= strandSeeds; seed++ {
		r := seededSoleRun(t, seed, 3, 3)
		ch, pa, x2 := tornSoleHolder(t, r, noPlant)
		if rp, got := r.read(ch); rp.Status != StatusOK || got[0] != 0x22 {
			t.Fatalf("seed %d: read %+v, block 0 %#x", seed, rp, got[0])
		}
		r.c.s.CrashRandom(uint32(pa))
		for !r.c.s.Node(uint32(pa)).Up() && r.c.step() {
		}
		r.tick(5_000_000)
		if got := r.c.listed(pa, ch); got.ListedIn != 0 || got.Whole != x2 || got.Version != x2 {
			t.Fatalf("seed %d: the torn member holds %+v, X2 %#x", seed, got, x2)
		}
		for b := range uint16(128) {
			if got := r.c.diskBlock(pa, ch, b)[0]; got != 0x22 {
				t.Fatalf("seed %d: block %d reads %#x", seed, b, got)
			}
		}
	}
}

// holdsAcked reports whether node n's store lists nothing of ch and holds version v of it, mapped or, after a restart's
// replay, gated whole until the PG's next decision, as its peering report names it and the epoch model's dlog counts it.
// A store still recovering or replaying its log, or draining before it does, counts as holding it: its index maps only
// part of what its log holds until it serves.
func (c *rcluster) holdsAcked(n int, ch PoolChunk, v uint64) bool {
	s := c.reps[n].Store()
	if s.phase != serving && s.phase != failed {
		return true
	}
	x, _ := s.Index().Chunk(ch.Pool, ch.Chunk)
	return x.ListedIn == 0 && max(x.Version, s.Settled(ch.Pool, ch.Chunk)) >= v
}

// Regression (#162, seed 1112 of TestALeftMemberDownAtItsMovesEndKeepsAcknowledgedWritesOnTheRealGroup): a rep2 PG drains
// a member to a third disk and the interval recovers. Y is acknowledged on all three; the new member crashes and restarts,
// its replay gating Y until the PG's next decision, so its index maps only X. The table removing the leaving member, made
// before the leader hears the new one's ask for a new interval, keeps Y: the new member holds it, and maps it once the next interval decides.
func TestAMoveEndingWhileAMemberHoldsAnAcknowledgedWriteGatedKeepsIt(t *testing.T) {
	t.Parallel()
	r := seededSoleRun(t, 1, 2, 3)
	c := r.c
	ch := chunkIn(pg0, 1, 0)
	c.until(c.write(pg0, ch, 0, bytes.Repeat([]byte{0x11}, core.BlockSize)))
	c.settle()
	ms := r.members()
	leaving := ms[1].Disk
	r.a.moves = true
	r.a.drain[leaving] = true
	r.publish()
	if ms = r.members(); len(ms) != 3 {
		t.Fatalf("no move: members %v", ms)
	}
	n := c.node(ms[2].Disk)
	c.untilActive()
	c.settle()
	id := c.write(pg0, ch, 0, bytes.Repeat([]byte{0x22}, core.BlockSize))
	c.until(id)
	y := c.reply(id).Version
	c.s.Crash(uint32(n), func(int, int, core.LBA) bool { return false })
	c.s.Restart(uint32(n))
	for !c.reps[n].Store().Serving() {
		if !c.step() {
			t.Fatal("the new member never replayed")
		}
	}
	if x := c.listed(n, ch); x.Version >= y {
		t.Fatalf("new member %+v: the shape needs its index short of Y %#x", x, y)
	}
	if !c.holdsAcked(n, PoolChunk{testPool, ch}, y) {
		t.Fatalf("the new member holds acknowledged Y %#x gated, yet counts as lacking it", y)
	}
	r.a.unheard(c)
	r.publish()
	if slices.ContainsFunc(r.members(), func(m Member) bool { return m.Disk == leaving }) {
		t.Fatalf("no removal: members %v", r.members())
	}
	r.tick(10_000_000)
	if x := c.listed(n, ch); x.Whole < y || x.ListedIn != 0 {
		t.Fatalf("after the move's end the new member maps %+v, not acknowledged Y %#x", x, y)
	}
}

// Regression (#190, seed 257728358984 of TestPeeringKeepsAcknowledgedWritesAcrossPrimariesOnTheRealGroup): as #162, but
// the table removing the leaving member comes while the restarted new member still replays its log, its index not yet
// mapping Y. The member holds Y in its log, which no one can see until it serves; once it does, it maps Y.
func TestAMoveEndingWhileAMemberReplaysAnAcknowledgedWriteKeepsIt(t *testing.T) {
	t.Parallel()
	r := seededSoleRun(t, 1, 2, 3)
	c := r.c
	ch := chunkIn(pg0, 1, 0)
	c.until(c.write(pg0, ch, 0, bytes.Repeat([]byte{0x11}, core.BlockSize)))
	c.settle()
	leaving := r.members()[1].Disk
	r.a.moves = true
	r.a.drain[leaving] = true
	r.publish()
	ms := r.members()
	if len(ms) != 3 {
		t.Fatalf("no move: members %v", ms)
	}
	n := c.node(ms[2].Disk)
	c.untilActive()
	c.settle()
	id := c.write(pg0, ch, 0, bytes.Repeat([]byte{0x22}, core.BlockSize))
	c.until(id)
	y := c.reply(id).Version
	c.s.Crash(uint32(n), func(int, int, core.LBA) bool { return false })
	c.s.Restart(uint32(n))
	for c.reps[n].Store().Phase() != "replaying" {
		if !c.step() {
			t.Fatal("the new member never replayed")
		}
	}
	if x := c.listed(n, ch); x.Version >= y {
		t.Fatalf("new member %+v: the shape needs its index short of Y %#x", x, y)
	}
	if !c.holdsAcked(n, PoolChunk{testPool, ch}, y) {
		t.Fatalf("the new member, replaying the log that holds acknowledged Y %#x, counts as lacking it", y)
	}
	r.a.unheard(c)
	r.publish()
	if slices.ContainsFunc(r.members(), func(m Member) bool { return m.Disk == leaving }) {
		t.Fatalf("no removal: members %v", r.members())
	}
	r.tick(10_000_000)
	if x := c.listed(n, ch); x.Whole < y || x.ListedIn != 0 {
		t.Fatalf("after the move's end the new member maps %+v, not acknowledged Y %#x", x, y)
	}
}
