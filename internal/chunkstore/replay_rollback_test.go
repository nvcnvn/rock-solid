package chunkstore

import (
	"bytes"
	"cmp"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// rollbackRun is rep2 with X acknowledged on both members and Y, never acknowledged, on the primary alone, the two cut
// apart while Y was ordered.
type rollbackRun struct {
	*soleRun
	ch   core.ChunkID
	p, m uint32
}

func newRollbackRun(t *testing.T, seed uint64) *rollbackRun {
	r := seededSoleRun(t, seed, 2, 3)
	c := r.c
	ch := chunkIn(pg0, 1, 0)
	id := c.write(pg0, ch, 0, bytes.Repeat([]byte{0x11}, core.BlockSize))
	c.until(id)
	c.settle()
	ms := r.members()
	rr := &rollbackRun{soleRun: r, ch: ch, p: ms[0].Disk, m: ms[1].Disk}
	plantAll(c, func(p *replicaPlants) { p.noRecovery = true })
	c.s.Partition(rr.node(rr.p), rr.node(rr.m), true)
	c.write(pg0, ch, core.BlockSize, bytes.Repeat([]byte{0x22}, core.BlockSize))
	c.runFor(5_000)
	return rr
}

func (r *rollbackRun) node(d uint32) uint32 { return uint32(r.c.node(d)) }

func (r *rollbackRun) heal() { r.c.s.Heal(r.node(r.p), r.node(r.m)) }

// restart crashes the primary's node and starts it again.
func (r *rollbackRun) restart() {
	r.c.s.CrashRandom(r.node(r.p))
	r.c.s.Restart(r.node(r.p))
}

// dropY has a peering of the next interval drop Y, the primary listing the chunk for it while its image is X.
func (r *rollbackRun) dropY(t *testing.T) {
	t.Helper()
	_, e := r.c.table.entry(pg0)
	r.a.asks = []PGInterval{{pg0, e.Interval}}
	r.publish()
	r.heal()
	r.tick(5_000_000)
	if l := r.c.listed(r.c.node(r.p), r.ch); l.ListedIn != 0 || l.Version == 0 || r.gatedY() {
		t.Fatalf("primary %+v: the shape needs it holding X, Y dropped, and listing nothing", l)
	}
}

// gatedY reports whether the primary's store still keeps a version of the chunk gated.
func (r *rollbackRun) gatedY() bool {
	return slices.Contains(chunksOf(r.c.reps[r.c.node(r.p)].Store().Unsettled(nil)), r.ch)
}

// loseMemberAndRead has the other member's disk die and be declared lost, lets recovery run and reads X back, and
// the dropped Y's block as zero.
func (r *rollbackRun) loseMemberAndRead(t *testing.T) {
	t.Helper()
	rp, data := r.xAfterLoss(t)
	if !readsX(rp, data) {
		t.Fatalf("X read %+v %x; primary %+v; members %v", rp, data[:min(1, len(data))], r.c.listed(r.c.node(r.p), r.ch), r.members())
	}
	if len(data) != 2*core.BlockSize || !bytes.Equal(data[core.BlockSize:], make([]byte, core.BlockSize)) {
		t.Fatalf("the dropped Y reads back: %d bytes, block 1 starts %x", len(data), data[min(core.BlockSize, len(data)-1):][:1])
	}
}

func (r *rollbackRun) xAfterLoss(t *testing.T) (Response, []byte) {
	t.Helper()
	r.lose(r.m)
	r.tick(DegradedRefillAfter + 2_000_000)
	r.declare(t, r.m)
	r.tick(5_000_000)
	plantAll(r.c, func(p *replicaPlants) { p.noRecovery = false })
	r.tick(60_000_000)
	return r.readLen(r.ch, 2*core.BlockSize)
}

func readsX(rp Response, data []byte) bool {
	return rp.Status == StatusOK && len(data) > 0 && data[0] == 0x11
}

// The rollback shapes, each up to the other member's loss.
func restartPending(_ *testing.T, r *rollbackRun) {
	r.restart()
	r.heal()
	r.tick(10_000_000)
}

func restartAfterDrop(t *testing.T, r *rollbackRun) {
	r.dropY(t)
	r.restart()
	r.tick(10_000_000)
}

func decideAfterRestart(t *testing.T, r *rollbackRun) {
	restartAfterDrop(t, r)
	_, e := r.c.table.entry(pg0)
	r.a.asks = []PGInterval{{pg0, e.Interval}}
	r.publish()
	r.tick(5_000_000)
}

func bouncePending(_ *testing.T, r *rollbackRun) {
	r.lose(r.p)
	r.tick(3_000_000)
	r.back(r.p)
	r.heal()
	r.tick(5_000_000)
}

func bounceAfterDrop(t *testing.T, r *rollbackRun) {
	r.dropY(t)
	r.lose(r.p)
	r.tick(3_000_000)
	r.back(r.p)
	r.tick(5_000_000)
}

func TestARestartedPrimaryRollsBackItsPendingWrite(t *testing.T) {
	t.Parallel()
	for seed := uint64(1); seed <= 3; seed++ {
		r := newRollbackRun(t, seed)
		restartPending(t, r)
		r.loseMemberAndRead(t)
	}
}

func TestAPrimaryRestartedAfterItsDropServesFromItsFlag(t *testing.T) {
	t.Parallel()
	for seed := uint64(1); seed <= 3; seed++ {
		r := newRollbackRun(t, seed)
		restartAfterDrop(t, r)
		r.loseMemberAndRead(t)
	}
}

// A restarted primary decides again with the other member up, then that member's disk goes before recovery.
func TestARestartedPrimaryKeepsItsDropsAcrossItsNextDecision(t *testing.T) {
	t.Parallel()
	r := newRollbackRun(t, 1)
	decideAfterRestart(t, r)
	r.loseMemberAndRead(t)
}

func TestABouncedPrimaryWithItsWritePendingRollsItBack(t *testing.T) {
	t.Parallel()
	r := newRollbackRun(t, 1)
	bouncePending(t, r)
	r.loseMemberAndRead(t)
}

func TestABouncedPrimaryKeepsTheImageOfItsDroppedWrite(t *testing.T) {
	t.Parallel()
	r := newRollbackRun(t, 1)
	bounceAfterDrop(t, r)
	r.loseMemberAndRead(t)
}

// Each replay rollback plant loses X, or brings back the dropped Y, on the shape that needs its rule.
func TestReplayRollbackPlantsLoseX(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		set   func(*replicaPlants, *plants)
		shape func(*testing.T, *rollbackRun)
	}{
		{"mapOnReplay", func(_ *replicaPlants, s *plants) { s.mapOnReplay = true }, restartPending},
		{"replayForgetsDrops", func(_ *replicaPlants, s *plants) { s.replayForgetsDrops = true }, restartAfterDrop},
		{"ignoreImageFlag", func(_ *replicaPlants, s *plants) { s.ignoreImageFlag = true }, restartAfterDrop},
		{"mapOnDemote", func(p *replicaPlants, _ *plants) { p.mapOnDemote = true }, bouncePending},
	} {
		r := newRollbackRun(t, 1)
		c := r.c
		tc.set(&c.replicaPlants, &c.storePlants)
		for n := range c.reps {
			tc.set(&c.reps[n].plant, &c.reps[n].Store().plant)
		}
		tc.shape(t, r)
		if rp, data := r.xAfterLoss(t); readsX(rp, data) && len(data) == 2*core.BlockSize && bytes.Equal(data[core.BlockSize:], make([]byte, core.BlockSize)) {
			t.Errorf("%s: X still reads, without Y", tc.name)
		}
	}
}

// The primary persists the decision that drops Y, which drops it there and then, and the other member's acknowledgement
// of its own list never comes, so the lead does not activate before the next peering.
func TestADecisionPersistedAndNotActivatedKeepsItsDrops(t *testing.T) {
	t.Parallel()
	r := newRollbackRun(t, 1)
	_, e := r.c.table.entry(pg0)
	r.a.asks = []PGInterval{{pg0, e.Interval}}
	r.publish()
	r.heal()
	for i := 0; r.gatedY(); i++ {
		if i == 100_000 {
			t.Fatal("the primary never persisted the dropping decision")
		}
		r.c.runFor(10)
	}
	r.c.s.Partition(r.node(r.p), r.node(r.m), true)
	if i := r.c.reps[r.c.node(r.p)].lead(pg0); i < 0 || r.c.reps[r.c.node(r.p)].leads[i].active {
		t.Fatal("the shape needs the lead not yet active")
	}
	r.loseMemberAndRead(t)
}

// The primary's own entry for the chunk whose Y it dropped is an image entry, which lists nothing, and a restart replays it
// dropping Y again.
func TestThePrimarysEntryForItsDroppedWriteIsAnImageEntry(t *testing.T) {
	t.Parallel()
	r := newRollbackRun(t, 1)
	r.dropY(t)
	x := r.c.listed(r.c.node(r.p), r.ch)
	r.restart()
	r.c.runFor(1_000_000)
	if l := r.c.listed(r.c.node(r.p), r.ch); l.ListedIn != 0 || l.Version != x.Version || r.gatedY() {
		t.Fatalf("primary after a restart %+v, before %+v: Y back, or the chunk listed", l, x)
	}
}

// After a restart, the versions replay holds gated keep the replay point before their records, as logged again once they
// lag a replay window, and their segments from the cleaner, until a decision settles them, a whole one and one a crash
// tore alike; mapped, they count live where they lie.
func TestReplayGatedVersionsKeepTheirSegmentsAndTheReplayPoint(t *testing.T) {
	t.Parallel()
	h := newHarness(t, cleanConfig())
	h.oracle = sim.NewOracle[writtenRecord](0, newStoreModel())
	whole, torn := chunk(2), chunk(3)
	h.persist(0, 1, 2, nil)
	h.gated(whole, 0, fill(4*core.BlockSize, 0x7e), 2)
	h.settle()
	rec := len(h.records)
	h.gated(torn, 0, pattern(9, core.ChunkSize), 2)
	for first := uint64(0); ; h.step() {
		if first == 0 && len(h.records) > rec {
			first = h.records[rec].lsn
		}
		if first != 0 && h.s.Log().DurableLSN() >= first+2 {
			break
		}
	}
	restart(h)
	if got := chunksOf(h.s.Unsettled(nil)); !slices.Contains(got, whole) || !slices.Contains(got, torn) {
		t.Fatalf("replay left %v gated", got)
	}
	for i := range 300 {
		id := h.write(chunk(1), 0, fill(64*core.BlockSize, byte(i)), 0)
		h.settle()
		h.ok(id)
	}
	h.clean(1000)
	var segs []uint32
	oldest := uint64(0)
	for _, o := range h.s.ops {
		for _, it := range o.items {
			if o.req.Gated && it.state == itemDurable {
				segs = append(segs, uint32(uint64(it.lba)/uint64(h.s.sb.SegmentBlocks)))
				oldest = cmp.Or(min(oldest, it.lsn), it.lsn)
			}
		}
	}
	if got := h.s.replayPoint(); got >= oldest {
		t.Fatalf("replay point %d past the gated record at LSN %d", got, oldest)
	}
	for _, s := range segs {
		if u, _ := h.s.Log().Usage(s); u.State != disklog.SegmentUsed || h.s.Log().Cleanable(s) {
			t.Fatalf("segment %d holding a gated record is %+v, cleanable %v", s, u, h.s.Log().Cleanable(s))
		}
	}
	h.persist(0, 1, 3, nil)
	h.settleChunk(whole, h.s.Newest(testPool, whole))
	h.settleChunk(torn, h.s.Newest(testPool, torn))
	if got := chunksOf(h.s.Unsettled(nil)); len(got) != 0 {
		t.Fatalf("the decision left %v gated", got)
	}
	if got := h.readNow(whole, 0, 4*core.BlockSize); !bytes.Equal(got, fill(4*core.BlockSize, 0x7e)) {
		t.Fatalf("the whole version reads %x", got[:8])
	}
	h.holds()
}

// restartMember writes X to rep2's PG, restarts its member's node and lets 10 s pass with the PG in its interval, its
// store's index then mapping X, or not, and the chunks it keeps gated.
func restartMember(t *testing.T, seed uint64, plant func(*replicaPlants)) (mapped bool, gated []core.ChunkID) {
	r := seededSoleRun(t, seed, 2, 3)
	c := r.c
	plantAll(c, plant)
	ch := chunkIn(pg0, 1, 0)
	id := c.write(pg0, ch, 0, bytes.Repeat([]byte{0x11}, core.BlockSize))
	c.until(id)
	c.settle()
	m := c.node(r.members()[1].Disk)
	c.s.CrashRandom(uint32(m))
	c.s.Restart(uint32(m))
	r.tick(10_000_000)
	x, _ := c.reps[m].Store().Index().Chunk(testPool, ch)
	return x.Whole != 0, chunksOf(c.reps[m].Store().Unsettled(nil))
}

// A member restarts while its PG stays in its interval, so no decision of it comes on its own: the versions replay
// gated there settle once the member asks for a new interval (seed 410 of TestReplicatedWritesSurviveFaults).
func TestARestartedMemberSettlesItsReplayedWrites(t *testing.T) {
	t.Parallel()
	for seed := uint64(1); seed <= 3; seed++ {
		if mapped, gated := restartMember(t, seed, func(*replicaPlants) {}); !mapped || len(gated) != 0 {
			t.Fatalf("seed %d: the restarted member maps X %v, keeps %v gated", seed, mapped, gated)
		}
	}
}

// A restarted member that takes a write behind the versions its replay gated, while the PG is still in its old interval,
// answers the peering its ask starts: the write waits to be mapped behind them, its records durable, so its store has
// nothing unresolved (seed 1376 of TestPurgersOnStorageNodesFreeUnlinkedAndTruncatedFiles).
func TestARestartedMemberAnswersPeeringWithAWriteBehindItsGatedOnes(t *testing.T) {
	for seed := uint64(1); seed <= 3; seed++ {
		r := seededSoleRun(t, seed, 2, 3)
		c := r.c
		ch := chunkIn(pg0, 1, 0)
		c.until(c.write(pg0, ch, 0, bytes.Repeat([]byte{0x11}, core.BlockSize)))
		c.settle()
		m := c.node(r.members()[1].Disk)
		c.s.CrashRandom(uint32(m))
		c.s.Restart(uint32(m))
		for !c.reps[m].Store().Serving() {
			c.runFor(1_000)
		}
		if got := chunksOf(c.reps[m].Store().Unsettled(nil)); !slices.Contains(got, ch) {
			t.Fatalf("seed %d: replay left %v gated", seed, got)
		}
		c.write(pg0, ch, 0, bytes.Repeat([]byte{0x22}, core.BlockSize))
		c.runFor(100_000)
		r.tick(10_000_000)
		if got := chunksOf(c.reps[m].Store().Unsettled(nil)); len(got) != 0 {
			t.Fatalf("seed %d: the restarted member keeps %v gated", seed, got)
		}
		o := c.node(r.members()[0].Disk)
		want, _ := c.reps[o].Store().Index().Chunk(testPool, ch)
		got, _ := c.reps[m].Store().Index().Chunk(testPool, ch)
		peer, _, err := c.reps[m].Store().PeerState(testPool, 0, 1, nil)
		if want.Whole != want.Version || got.Whole != want.Whole || got.Version != want.Version || err != nil || len(peer) != 1 || peer[0].Whole != want.Whole || peer[0].Logged != want.Version {
			t.Fatalf("seed %d: the restarted member maps %+v and reports %+v (%v); the other maps %+v", seed, got, peer, err, want)
		}
	}
}

func TestAMemberThatNeverAsksKeepsItsReplayedWritesGated(t *testing.T) {
	t.Parallel()
	if mapped, gated := restartMember(t, 1, func(p *replicaPlants) { p.memberNoAsk = true }); mapped || len(gated) == 0 {
		t.Fatalf("memberNoAsk: the restarted member maps X %v, keeps %v gated", mapped, gated)
	}
}

// A whole chunk a member wrote to a slot, which replay then holds, counts live in its record's segment once a decision
// maps it, so a later overwrite takes its blocks back out.
func TestAReplayHeldSlotWriteCountsOnceMapped(t *testing.T) {
	h := newHarnessOn(t, testConfig(), slotGeometry)
	c := chunk(2)
	h.sync(h.persist(0, 1, 2, nil))
	v := MakeVersion(2, 1)
	h.sync(h.memberWrite(c, 0, core.BlocksPerChunk, v, 0xaa))
	if got := h.s.Log().SlotsInUse(nil); len(got) != 1 {
		t.Fatalf("the whole chunk took slots %v", got)
	}
	h.inv.Off(invReplay)
	restart(h)
	if got := chunksOf(h.s.Unsettled(nil)); !slices.Contains(got, c) {
		t.Fatalf("replay left %v gated", got)
	}
	h.sync(h.persist(0, 1, 3, nil))
	h.settleChunk(c, v)
	h.settle()
	h.holds()
	h.sync(h.memberWrite(c, 0, 4, MakeVersion(3, 1), 0xbb))
	h.holds()
}

// A whole chunk written to a slot flags its version's last entry: the chunk is whole at that version once it maps, and a
// member whose replay holds it and a write after it reports the later one whole to peering, which keeps both. Without
// the mark, peering drops the versions a member acknowledged after a slot write, and slot seeds 130, 354, 402, 418 and
// 930 of TestReplicatedWritesSurviveFaults find a primary missing writes it answered OK.
func TestASlotWriteIsWhole(t *testing.T) {
	h := newHarnessOn(t, testConfig(), slotGeometry)
	c := chunk(2)
	h.sync(h.persist(0, 1, 2, nil))
	v, w := MakeVersion(2, 1), MakeVersion(2, 2)
	h.sync(h.memberWrite(c, 0, core.BlocksPerChunk, v, 0xaa))
	if ch, _ := h.s.Index().Chunk(testPool, c); ch.Whole != v {
		t.Fatalf("the slot write left the chunk %+v, not whole at %#x", ch, v)
	}
	h.sync(h.memberWrite(c, 0, 1, w, 0xbb))
	h.inv.Off(invReplay)
	restart(h)
	got, _ := h.peerState(0, 1)
	if i := slices.IndexFunc(got, func(p ChunkPeer) bool { return p.Chunk == c }); i < 0 || got[i].Whole != w {
		t.Fatalf("the restarted member reports %+v, not %v whole at %#x", got, c, w)
	}
}

// A slot that a write replay holds overwrote, freed and taken again by another chunk's write replay also holds, stays in
// use until the second chunk lets it go and is then freed once. Freed while the second is held, the log can give the
// slot to a third write and free it twice: slot seed 322 of TestReplicatedWritesSurviveFaults then maps a slot the log
// holds free, and 594, 626, 898 and 914 panic on the second free.
func TestAReusedSlotOfTwoHeldWritesIsFreedOnce(t *testing.T) {
	h := newHarnessOn(t, testConfig(), slotGeometry)
	a, b := chunk(2), chunk(3)
	h.sync(h.persist(0, 1, 1, nil))
	h.sync(h.memberWrite(a, 0, core.BlocksPerChunk, MakeVersion(1, 1), 0xaa))
	first := h.slotsInUse()
	h.sync(h.persist(0, 1, 2, nil))
	h.sync(h.memberWrite(a, 0, core.BlocksPerChunk, MakeVersion(2, 1), 0xbb))
	h.sync(h.memberWrite(a, 0, 1, MakeVersion(2, 2), 0xbc))
	h.reuseUnfloored()
	h.sync(h.memberWrite(b, 0, core.BlocksPerChunk, MakeVersion(2, 1), 0xcc))
	if e, _ := h.s.Index().Lookup(testPool, b, 0); e.LBA != first[0] {
		t.Fatalf("b took the slot at %d, not a's first at %v", e.LBA, first)
	}
	h.sync(h.memberWrite(b, 0, core.BlocksPerChunk, MakeVersion(2, 2), 0xdd))
	h.inv.Off(invReplay)
	restart(h)
	h.sync(h.persist(0, 1, 3, nil))
	h.settleChunk(a, MakeVersion(2, 2))
	c := chunk(4)
	h.sync(h.memberWrite(c, 0, core.BlocksPerChunk, MakeVersion(3, 1), 0xee))
	if e, _ := h.s.Index().Lookup(testPool, c, 0); e.LBA == first[0] {
		t.Fatalf("c took the slot at %d that b's held write names", e.LBA)
	}
	h.settleChunk(b, MakeVersion(2, 2))
	h.settle()
	h.holds()
	h.checkSlots()
}

// A slot write replay holds that the decision then drops gives its slot back to the log, whether the store drops it
// once replay ended or replay drops it at the decision's marker: no map ever refers to the slot, so the index never
// frees it. A chunk that held an older slot keeps that one.
func TestADroppedHeldSlotWriteFreesItsSlot(t *testing.T) {
	t.Parallel()
	for _, older := range []bool{false, true} {
		h := newHarnessOn(t, testConfig(), slotGeometry)
		a := chunk(2)
		h.sync(h.persist(0, 1, 1, nil))
		keep := uint64(0)
		if older {
			keep = MakeVersion(1, 1)
			h.sync(h.memberWrite(a, 0, core.BlocksPerChunk, keep, 0xaa))
		}
		h.sync(h.persist(0, 1, 2, nil))
		h.sync(h.memberWrite(a, 0, core.BlocksPerChunk, MakeVersion(2, 1), 0xbb))
		h.inv.Off(invReplay)
		restart(h)
		h.sync(h.persist(0, 1, 3, []ChunkVersion{{Chunk: a, Version: keep}}))
		h.settleChunk(a, keep)
		h.settle()
		h.checkSlots()
		restart(h)
		h.checkSlots()
		if got := h.slotsInUse(); older != (len(got) == 1) {
			t.Fatalf("older %v: slots in use %v", older, got)
		}
	}
}

// reuseUnfloored lets the log reuse the chunk slots writes replay holds emptied, as a store that did not wait for the
// replay floor to pass them did, and syncs the writes the log needs to hand them out again.
func (h *harness) reuseUnfloored() {
	clear(h.s.overwrote)
	h.sync(h.write(chunk(5), 0, fill(core.BlockSize, 0x55), 0))
	h.sync(h.write(chunk(5), 0, fill(core.BlockSize, 0x56), 0))
}

// A slot waiting to go back on a held write that a decision then drops is queued once and freed once: TakeFreed keeps
// out of its list only the slots it adds itself, so dropSlot must not queue a slot already waiting. Overwrites after
// the drop move the replay floor past it, so a slot queued twice is freed twice and the log refuses the second.
func TestASlotWaitingOnADroppedHeldWriteIsFreedOnce(t *testing.T) {
	h := newHarnessOn(t, testConfig(), slotGeometry)
	a, b := chunk(2), chunk(3)
	h.sync(h.persist(0, 1, 1, nil))
	h.sync(h.memberWrite(a, 0, core.BlocksPerChunk, MakeVersion(1, 1), 0xaa))
	first := h.slotsInUse()
	h.sync(h.persist(0, 1, 2, nil))
	h.sync(h.memberWrite(a, 0, core.BlocksPerChunk, MakeVersion(2, 1), 0xbb))
	h.sync(h.memberWrite(a, 0, 1, MakeVersion(2, 2), 0xbc))
	h.reuseUnfloored()
	h.sync(h.memberWrite(b, 0, core.BlocksPerChunk, MakeVersion(2, 1), 0xcc))
	if e, _ := h.s.Index().Lookup(testPool, b, 0); e.LBA != first[0] {
		t.Fatalf("b took the slot at %d, not a's first at %v", e.LBA, first)
	}
	h.inv.Off(invReplay)
	restart(h)
	h.sync(h.persist(0, 1, 3, nil))
	h.settleChunk(a, MakeVersion(2, 2))
	if !slices.Contains(h.s.freed, first[0]) {
		t.Fatalf("slot %d is not waiting on b's held write: waiting %v", first[0], h.s.freed)
	}
	h.sync(h.persist(0, 1, 4, []ChunkVersion{{Chunk: b, Version: 0}}))
	h.settle()
	for i := range 4 * int(slotGeometry.SegmentCount) {
		h.tick(200_000_000)
		h.sync(h.memberWrite(chunk(6), 0, core.BlocksPerChunk, MakeVersion(4, uint32(i+1)), byte(i)))
	}
	h.holds()
	h.checkSlots()
	restart(h)
	h.settleChunk(chunk(6), MakeVersion(4, uint32(4*slotGeometry.SegmentCount)))
	h.checkSlots()
}

// A member's whole-chunk overwrites free each emptied slot once the replay floor passes the write that emptied it, after
// the checkpoint that moved the floor froze its segment table with the slot in use. A restart loads that table and
// replays nothing that empties the slot again, so the store frees every slot in use that no map refers to and no held
// write names, or the slot stays in use for good.
func TestSlotsFreedOnceTheFloorPassedThemStayFreeAfterARestart(t *testing.T) {
	h := newHarnessOn(t, testConfig(), slotGeometry)
	h.sync(h.persist(0, 1, 2, nil))
	n := 90
	for i := range n {
		h.tick(200_000_000)
		h.sync(h.memberWrite(chunk(2), 0, core.BlocksPerChunk, MakeVersion(2, uint32(i+1)), byte(i)))
	}
	h.checkSlots()
	h.inv.Off(invReplay)
	restart(h)
	h.sync(h.persist(0, 1, 3, nil))
	h.settleChunk(chunk(2), MakeVersion(2, uint32(n)))
	h.checkSlots()
}

// A checkpoint frozen before a gated write is mapped replays from before the write, which replay then holds until a
// decision settles it, mapping again the blocks the write overwrote: the cleaner frees no segment holding them until the
// replay floor passes the write. Freed and reused by that checkpoint's pieces, such a segment left the restarted index
// mapping a chunk into metadata, and the decision's mapping took its blocks from a metadata segment's live count (seed 28
// of TestMountsWriteBackUnderTheLeadersGrants).
func TestTheCleanerKeepsWhatAGatedWriteOverwroteUntilTheFloorPassesIt(t *testing.T) {
	h := newHarness(t, cleanConfig())
	h.inv.Off(invMove)
	h.inv.Off(invReads)
	c := chunk(2)
	h.sync(h.persist(0, 1, 2, nil))
	h.sync(h.write(c, 0, fill(4*core.BlockSize, 0x11), 0))
	for i := range 40 {
		h.sync(h.write(chunk(1), 0, fill(64*core.BlockSize, byte(i)), 0))
	}
	seg := uint32(uint64(h.s.ix.overlapping(nil, testPool, c, 0, 0, 4)[0].Header) / uint64(h.s.sb.SegmentBlocks))
	h.gated(c, 0, fill(4*core.BlockSize, 0x22), 2)
	h.settle()
	v := h.s.Newest(testPool, c)
	h.s.beginCheckpoint(&h.ctx, true, &h.out)
	h.commit(c, v)
	h.clean(int(h.s.sb.SegmentCount))
	if u, _ := h.s.Log().Usage(seg); u.State != disklog.SegmentUsed {
		t.Fatalf("segment %d holding what the gated write overwrote is %+v, the floor %d", seg, u, h.s.Log().ReplayFloor())
	}
	h.inv.Off(invReplay)
	restart(h)
	h.holds()
	if got := h.readNow(c, 0, 4*core.BlockSize); !bytes.Equal(got, fill(4*core.BlockSize, 0x11)) {
		t.Fatalf("before the decision the chunk reads %x, not the version replay maps", got[:8])
	}
	h.sync(h.persist(0, 1, 3, nil))
	h.settleChunk(c, v)
	if got := h.readNow(c, 0, 4*core.BlockSize); !bytes.Equal(got, fill(4*core.BlockSize, 0x22)) {
		t.Fatalf("the gated write reads %x", got[:8])
	}
	h.holds()
}

// The chunk slot a gated write emptied when the decision mapped it stays out of the log's free slots until the replay
// floor passes the write: replay from a checkpoint frozen before the mapping holds the write and maps the chunk to the
// slot again. Given to another chunk, the slot left the first chunk reading the other's bytes until the decision.
func TestASlotAGatedWriteEmptiedWaitsUntilTheFloorPassesIt(t *testing.T) {
	h := newHarnessOn(t, testConfig(), slotGeometry)
	h.inv.Off(invMove)
	h.inv.Off(invReads)
	a, b := chunk(2), chunk(3)
	old, gated, other := pattern(1, core.ChunkSize), pattern(2, core.ChunkSize), pattern(3, core.ChunkSize)
	h.sync(h.persist(0, 1, 2, nil))
	h.sync(h.write(chunk(4), 0, pattern(4, core.ChunkSize), 0))
	h.sync(h.write(a, 0, old, 0))
	slot, _ := h.s.Index().Lookup(testPool, a, 0)
	h.gated(a, 0, gated, 2)
	h.settle()
	v := h.s.Newest(testPool, a)
	h.s.beginCheckpoint(&h.ctx, true, &h.out)
	h.commit(a, v)
	h.settle()
	h.sync(h.write(chunk(5), 0, fill(core.BlockSize, 0x55), 0))
	h.sync(h.write(b, 0, other, 0))
	if e, _ := h.s.Index().Lookup(testPool, b, 0); e.LBA == slot.LBA {
		t.Fatalf("b took a's old slot at %d, the floor %d", e.LBA, h.s.Log().ReplayFloor())
	}
	h.checkSlots()
	h.inv.Off(invReplay)
	restart(h)
	h.holds()
	if got := h.readNow(a, 0, core.ChunkSize); !bytes.Equal(got, old) {
		t.Fatalf("before the decision a reads %x, not the version replay maps", got[:8])
	}
	h.sync(h.persist(0, 1, 3, nil))
	h.settleChunk(a, v)
	if got := h.readNow(b, 0, core.ChunkSize); !bytes.Equal(got, other) {
		t.Fatalf("b reads %x", got[:8])
	}
	h.holds()
	h.checkSlots()
}

// A gated write its PG has not decided holds the replay floor: the store names it as the floor's
// holder, gated, with when it became durable and the log bytes made durable since, and counts the
// chunk slot another gated write emptied past the floor as waiting on it. Once the write is decided,
// nothing holds the floor.
func TestDiskFactsGiveTheReplayFloorAndWhatWaitsOnIt(t *testing.T) {
	h := newHarnessOn(t, testConfig(), slotGeometry)
	h.inv.Off(invMove)
	h.inv.Off(invReads)
	a, b := chunk(2), chunk(3)
	h.sync(h.persist(0, 1, 2, nil))
	h.sync(h.write(chunk(4), 0, pattern(4, core.ChunkSize), 0))
	h.sync(h.write(b, 0, pattern(1, core.ChunkSize), 0))
	if f := h.s.ReplayFloor(); f.Held || f.Slots != 0 || f.WindowBytes != h.s.cfg.Log.MaxReplayBytes {
		t.Fatalf("with no gated write: %+v", f)
	}
	before := h.ctx.Now
	h.gated(a, 0, fill(4*core.BlockSize, 0x22), 2)
	h.settle()
	h.gated(b, 0, pattern(2, core.ChunkSize), 2)
	h.settle()
	h.commit(b, h.s.Newest(testPool, b))
	h.settle()
	f := h.s.ReplayFloor()
	if !f.Held || !f.Gated || f.Pool != testPool || f.Chunk != a || f.At < before || f.At > h.ctx.Now || f.LagBytes < core.BlockSize || f.Slots != 1 {
		t.Fatalf("an undecided gated write under a slot emptied past it: %+v", f)
	}
	h.commit(a, h.s.Newest(testPool, a))
	h.settle()
	if f := h.s.ReplayFloor(); f.Held {
		t.Fatalf("a decided write still holds the floor: %+v", f)
	}
}

// A member's write is not gated, so it is mapped once durable, but replay holds it all the same when its interval is at
// or past the PG's newest persisted decision: the cleaner keeps the segment holding what it overwrote until the replay
// floor passes it too. Freed, that segment was reused for metadata, and the restarted store's settle of the write took
// its blocks from a metadata segment's live count (seed 11 of TestMountsWriteBackUnderTheLeadersGrants).
func TestTheCleanerKeepsWhatAMemberWriteReplayHoldsOverwroteUntilTheFloorPassesIt(t *testing.T) {
	h := newHarness(t, cleanConfig())
	h.inv.Off(invMove)
	h.inv.Off(invReads)
	c := chunk(2)
	h.sync(h.persist(0, 1, 2, nil))
	h.sync(h.write(c, 0, fill(4*core.BlockSize, 0x11), 0))
	for i := range 40 {
		h.sync(h.write(chunk(1), 0, fill(64*core.BlockSize, byte(i)), 0))
	}
	seg := uint32(uint64(h.s.ix.overlapping(nil, testPool, c, 0, 0, 4)[0].Header) / uint64(h.s.sb.SegmentBlocks))
	h.s.beginCheckpoint(&h.ctx, true, &h.out)
	v := MakeVersion(2, 1)
	h.sync(h.writeReq(c, 0, fill(4*core.BlockSize, 0x22), Request{Version: v}))
	h.clean(int(h.s.sb.SegmentCount))
	if u, _ := h.s.Log().Usage(seg); u.State != disklog.SegmentUsed {
		t.Fatalf("segment %d holding what the member's write overwrote is %+v, the floor %d", seg, u, h.s.Log().ReplayFloor())
	}
	h.inv.Off(invReplay)
	restart(h)
	h.holds()
	if got := h.readNow(c, 0, 4*core.BlockSize); !bytes.Equal(got, fill(4*core.BlockSize, 0x11)) {
		t.Fatalf("before the decision the chunk reads %x, not the version replay maps", got[:8])
	}
	h.sync(h.persist(0, 1, 3, nil))
	h.settleChunk(c, v)
	if got := h.readNow(c, 0, 4*core.BlockSize); !bytes.Equal(got, fill(4*core.BlockSize, 0x22)) {
		t.Fatalf("the member's write reads %x", got[:8])
	}
	h.holds()
}

// A member's whole-chunk overwrites each empty a slot that waits for the replay floor, and add almost no log bytes to
// pace checkpoints: once room runs short the store checkpoints and has a segment header name the manifest itself, or
// the waiting slots fill the disk and the writes wait for room for good.
func TestAMembersWholeChunkOverwritesNeverFillTheDiskWithSlotsWaitingOnTheFloor(t *testing.T) {
	h := newHarnessOn(t, testConfig(), slotGeometry)
	h.inv.Off(invReads)
	h.sync(h.persist(0, 1, 2, nil))
	for i := range 4 * int(slotGeometry.SegmentCount) {
		h.tick(200_000_000)
		h.sync(h.memberWrite(chunk(2), 0, core.BlocksPerChunk, MakeVersion(2, uint32(i+1)), byte(i)))
	}
	h.holds()
	h.checkSlots()
}

// A checkpoint that fails for NoSpace keeps the replay LSN it began with and its frozen memtable
// (TestCheckpointFailedKeepsFrozenMemtable), though no manifest passes that LSN: the store still
// checkpoints for the slots waiting on the floor, rather than take the failed one for done and
// only ever ask a header to name the older manifest.
func TestAFailedCheckpointDoesNotStopTheStoreCheckpointingForSlotsWaitingOnTheFloor(t *testing.T) {
	h := newHarnessOn(t, testConfig(), slotGeometry)
	h.inv.Off(invReads)
	h.sync(h.persist(0, 1, 2, nil))
	for i := range 4 * int(slotGeometry.SegmentCount) {
		if i == 16 {
			tree := h.s.Index().Tree()
			if _, err := tree.BeginFlush(); err != nil {
				t.Fatal(err)
			}
			h.s.replayLSN = h.s.replayPoint()
			h.s.piecesDead(tree.FlushFailed())
		}
		h.tick(200_000_000)
		h.sync(h.memberWrite(chunk(2), 0, core.BlocksPerChunk, MakeVersion(2, uint32(i+1)), byte(i)))
	}
	h.holds()
	h.checkSlots()
}

// A floor checkpoint that takes the last free segment leaves none for the ordinary round that
// would name it: the store must not have the lanes open a segment then, or writes that still fit
// their lanes' open segments fail NoSpace.
func TestNamingTheNewestManifestWithNoFreeSegmentLeavesWritesAppending(t *testing.T) {
	cfg := testConfig()
	cfg.CleanFree = 2
	h := newHarnessOn(t, cfg, slotGeometry)
	h.inv.Off(invReads)
	h.sync(h.persist(0, 1, 2, nil))
	i := 0
	for ; h.s.Log().NewestReplay() == 0; i++ {
		h.tick(200_000_000)
		h.sync(h.memberWrite(chunk(2), 0, core.BlocksPerChunk, MakeVersion(2, uint32(i+1)), byte(i)))
	}
	if free := h.s.Log().FreeOutsideReserve(); free != 0 {
		t.Fatalf("the floor checkpoint left %d segments free", free)
	}
	for range 2 {
		h.tick(200_000_000)
		h.sync(h.memberWrite(chunk(2), 0, core.BlocksPerChunk, MakeVersion(2, uint32(i+1)), byte(i)))
		i++
	}
}

// Regression (seed 22192 of the fault run, issue #57): the run rotted bits on a primary whose index
// was rebuilding and on one whose disk fault was pending, so both lost their logs and left PG 0
// below min_live, where its primary rightly serves no reads.
func TestRotLandsOnlyOnAPrimaryNoFaultWillRestart(t *testing.T) {
	if _, err := runFaultsOn(t, 22192, 2, 24, nil, slotSeed(22192, 16), true, false); err != nil {
		t.Fatal(err)
	}
}

// Once the floor checkpoint takes the last segment free outside the reserve, the store still has a
// segment header name its manifest, or the floor never passes the emptied slots, the cleaner never
// finds a victim and every write fails NoSpace once the lanes' open segments fill.
func TestWholeChunkOverwritesGoOnOnceNoSegmentIsFreeOutsideTheReserve(t *testing.T) {
	cfg := testConfig()
	cfg.CleanFree = 2
	cfg.Log.NoReserve, cfg.Log.Reserve = false, 8
	h := newHarnessOn(t, cfg, slotGeometry)
	h.inv.Off(invReads)
	h.sync(h.persist(0, 1, 2, nil))
	for i := range 4 * int(slotGeometry.SegmentCount) {
		h.tick(200_000_000)
		h.sync(h.memberWrite(chunk(2), 0, core.BlocksPerChunk, MakeVersion(2, uint32(i+1)), byte(i)))
	}
	h.holds()
	h.checkSlots()
}
