package chunkstore

import (
	"bytes"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// rotAt makes block b of ch bad on disk d with effect, returning the LBA it was stored at.
func (c *rcluster) rotAt(d int, ch core.ChunkID, b uint16, effect sim.FaultEffect) core.LBA {
	c.t.Helper()
	e, ok := c.reps[d].Store().Index().Lookup(testPool, ch, b)
	if !ok || e.LBA == 0 {
		c.t.Fatalf("disk %d maps no block %d", d+1, b)
	}
	lba := e.BlockLBA(b)
	if effect == 0 {
		c.s.Node(uint32(d)).Disk(0).FlipBit(lba, 100, 1)
	} else {
		c.s.Node(uint32(d)).Disk(0).StickyBad(lba, lba, effect)
	}
	c.noteRot(d, ch, uint64(b), e.Version)
	return lba
}

// storedAt is the LBA disk d's live map stores block b of ch at.
func (c *rcluster) storedAt(d int, ch core.ChunkID, b uint16) core.LBA {
	e, _ := c.reps[d].Store().Index().Lookup(testPool, ch, b)
	return e.BlockLBA(b)
}

func TestARottenBlockIsReadFromAMemberAndRewritten(t *testing.T) {
	t.Parallel()
	for _, effect := range []sim.FaultEffect{0, sim.DamageRead} {
		c := newRCluster(t, rtable(4, 2))
		ch := chunkIn(pg0, 4, 0)
		c.writeWhole(pg0, ch, 2, 1, 0xaa)
		p := c.primary(pg0)
		bad := c.rotAt(p, ch, 2, effect)
		if got := c.readNow(pg0, ch, 2*core.BlockSize, core.BlockSize); !bytes.Equal(got, bytes.Repeat([]byte{0xaa}, core.BlockSize)) {
			t.Fatalf("effect %d: the read of the rotten block answered % x...", effect, got[:8])
		}
		c.settle()
		if at := c.storedAt(p, ch, 2); at == bad || at == 0 {
			t.Fatalf("effect %d: the block is still stored at %d", effect, at)
		}
		if got := c.diskBlock(p, ch, 2); !bytes.Equal(got, bytes.Repeat([]byte{0xaa}, core.BlockSize)) {
			t.Fatalf("effect %d: the rewritten block holds % x...", effect, got[:8])
		}
		st := c.reps[p].Store()
		_, before := st.Errors()
		c.readNow(pg0, ch, 2*core.BlockSize, core.BlockSize)
		if _, after := st.Errors(); after.N != before.N || st.RepairStats().Repaired != 1 {
			t.Fatalf("effect %d: checksum failures %d then %d, %+v", effect, before.N, after.N, st.RepairStats())
		}
	}
}

func TestAnUnreadableBlockIsRepaired(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 0, 4, 0xaa)
	p := c.primary(pg0)
	bad := c.rotAt(p, ch, 1, sim.FailIO)
	if got := c.readNow(pg0, ch, 0, 4*core.BlockSize); !bytes.Equal(got, bytes.Repeat([]byte{0xaa}, 4*core.BlockSize)) {
		t.Fatal("the read over the unreadable block answered other bytes")
	}
	c.settle()
	if at := c.storedAt(p, ch, 1); at == bad || at == 0 {
		t.Fatalf("the block is still stored at %d", at)
	}
	if st := c.reps[p].Store(); st.RepairStats().Repaired != 4 {
		t.Fatalf("repaired %+v; an I/O error leaves each block of its read to repair", st.RepairStats())
	}
}

// A repair whose copy comes back after a newer write mapped the block leaves the newer version.
func TestARepairLosesToANewerWrite(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 2, 1, 0xaa)
	p := c.primary(pg0)
	old, oldVer := c.storedAt(p, ch, 2), c.newest(p, ch)
	c.writeWhole(pg0, ch, 2, 1, 0xbb)
	c.call(p, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
		buf, _ := ctx.Pool.AllocZeroed(core.BlockSize)
		copy(ctx.Pool.Bytes(buf), bytes.Repeat([]byte{0xaa}, core.BlockSize))
		r.st.SupplyBase(ctx, BaseFetch{Pool: testPool, Chunk: ch, Block: 2, Version: oldVer, LBA: old}, buf, nil, &r.sout)
		r.drain(ctx, out)
	})
	c.settle()
	if st := c.reps[p].Store(); len(st.rep.sent) != 0 {
		t.Fatalf("the repair's copy is still in the log's hands: %d", len(st.rep.sent))
	}
	if got := c.diskBlock(p, ch, 2); !bytes.Equal(got, bytes.Repeat([]byte{0xbb}, core.BlockSize)) {
		t.Fatalf("the block holds % x... after a late repair", got[:8])
	}
	if e, _ := c.reps[p].Store().Index().Lookup(testPool, ch, 2); e.Version == oldVer {
		t.Fatal("the live map went back to the old version")
	}
}

// A repair's fetch holds nothing on the disk while a member answers, and a base fetch has no
// deadline: the bad block can be overwritten, its segment cleaned, freed and reused, and a later
// version of the same block logged at the same LBA before the copy comes back. The copy entry then
// names a source the live map stores again, under a newer version, and must leave it: the test
// hands the store that late answer, the fetch of the first version naming the LBA the second is at.
func TestARepairOfAnOldVersionLeavesANewerOneStoredAtItsLBA(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 2, 1, 0xaa)
	p := c.primary(pg0)
	oldVer := c.newest(p, ch)
	c.writeWhole(pg0, ch, 2, 1, 0xbb)
	at := c.storedAt(p, ch, 2)
	c.call(p, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
		buf, _ := ctx.Pool.AllocZeroed(core.BlockSize)
		copy(ctx.Pool.Bytes(buf), bytes.Repeat([]byte{0xaa}, core.BlockSize))
		r.st.SupplyBase(ctx, BaseFetch{Pool: testPool, Chunk: ch, Block: 2, Version: oldVer, LBA: at}, buf, nil, &r.sout)
		r.drain(ctx, out)
	})
	c.settle()
	if e, _ := c.reps[p].Store().Index().Lookup(testPool, ch, 2); e.Version == oldVer || e.BlockLBA(2) != at {
		t.Errorf("the live map stores the block as %+v, was at %d", e, at)
	}
	if got := c.readNow(pg0, ch, 2*core.BlockSize, core.BlockSize); !bytes.Equal(got, bytes.Repeat([]byte{0xbb}, core.BlockSize)) {
		t.Fatalf("the acknowledged write reads back % x... after a late repair of the version below it", got[:8])
	}
}

// Recovery writes a chunk's image onto a returning or new member under one version, the chunk's,
// while the members that took the writes hold each block under the version that wrote it: a bad
// block on the refilled member is repaired from a clean one, which holds its bytes at another label.
func TestABadBlockRecoveryWroteIsRepaired(t *testing.T) {
	t.Parallel()
	c := newRClusterWith(t, rtable(4, 2), sim.New(1, sim.DefaultSettings()), scrubbing(20_000_000))
	a := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, a, 0, 1, 5)
	c.publish(c.next(func(t *Table) { mark(t, pg0, 3, MarkDown) }), true)
	c.writeWhole(pg0, a, 1, 1, 6)
	c.publish(c.next(func(t *Table) { mark(t, pg0, 3, MarkUp) }), true)
	c.runFor(RetryAfter)
	c.settle()
	if x := c.listed(2, a); x.ListedIn != 0 {
		t.Fatalf("disk 3 still lists the chunk: %+v", x)
	}
	c.blockIs(2, a, 0, 5)
	e2, _ := c.reps[2].Store().Index().Lookup(testPool, a, 0)
	e0, _ := c.reps[0].Store().Index().Lookup(testPool, a, 0)
	t.Logf("block 0 is at version %#x on disk 1 and %#x on refilled disk 3", e0.Version, e2.Version)
	bad := c.rotAt(2, a, 0, 0)
	c.runFor(45_000_000)
	st := c.reps[2].Store()
	if at := c.storedAt(2, a, 0); at == bad || st.RepairStats().Unrepaired != 0 {
		t.Fatalf("the refilled member's rotten block is still stored at %d: repair %+v, scrub %+v", at, st.RepairStats(), st.ScrubStats())
	}
	c.blockIs(2, a, 0, 5)
}

func TestABlockNoMemberHoldsStaysUnrepaired(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 2, 1, 0xaa)
	for d := range 3 {
		c.rotAt(d, ch, 2, 0)
	}
	p := c.primary(pg0)
	id := c.read(pg0, ch, 2*core.BlockSize, core.BlockSize, p)
	c.until(id)
	if rp := c.reply(id); rp.Status == StatusOK {
		t.Fatalf("a block no member holds whole answered %+v", rp)
	}
	c.settle()
	st := c.reps[p].Store()
	e, _ := st.Index().Lookup(testPool, ch, 2)
	want := UnrepairedBlock{Pool: testPool, Chunk: ch, Block: 2, Version: e.Version, LBA: e.BlockLBA(2)}
	if lost := st.Unrepaired(); len(lost) != 1 || lost[0] != want || st.RepairStats().Repaired != 0 {
		t.Fatalf("unrepaired %+v, want %+v; %+v", lost, want, st.RepairStats())
	}
	c.writeWhole(pg0, ch, 2, 1, 0xbb)
	if lost := st.Unrepaired(); len(lost) != 0 {
		t.Fatalf("an overwritten block is still unrepaired: %+v", lost)
	}
}

// A member that was not asked may hold the block whole, so a fetch that skipped one proves nothing lost.
func TestABlockAMemberDownMayHoldIsNotCountedLost(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 2, 1, 0xaa)
	p := c.primary(pg0)
	down := (p + 1) % 3
	c.publish(c.next(func(t *Table) { mark(t, pg0, uint32(down+1), MarkDown) }), true)
	for d := range 3 {
		if d != down {
			c.rotAt(d, ch, 2, 0)
		}
	}
	id := c.read(pg0, ch, 2*core.BlockSize, core.BlockSize, p)
	c.until(id)
	if rp := c.reply(id); rp.Status == StatusOK {
		t.Fatalf("a block no up member holds whole answered %+v", rp)
	}
	c.settle()
	if lost := c.reps[p].Store().Unrepaired(); len(lost) != 0 {
		t.Fatalf("a block the down member was not asked for counts lost: %+v", lost)
	}
}

// Regression (seeds 2 and 754 of TestReplicatedWritesSurviveFaults): a repair logged a bad block of
// a chunk slot as a copy entry, which moved the block out of the slot and left the slot in use with
// no map naming it as one. A slot's bad block is left in place: the scrub finds it and moves nothing.
func TestABadBlockInAChunkSlotIsRepaired(t *testing.T) {
	t.Parallel()
	set := sim.DefaultSettings()
	set.PoolBytes = 64 << 20
	edit := func(cfg *Config) {
		faultConfig(slotDisks)(cfg)
		scrubbing(4_000_000)(cfg)
	}
	c := newRClusterOnDisks(t, rtable(4, 2), sim.New(1, set), edit, slotSeedGeometry)
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 0, core.BlocksPerChunk, 0xaa)
	m := (c.primary(pg0) + 1) % 3
	st := c.reps[m].Store()
	e, _ := st.Index().Lookup(testPool, ch, 5)
	slot, inSlot := st.Index().slotOf(e)
	if !inSlot {
		t.Fatalf("the member's whole-chunk write took no slot: %+v", e)
	}
	c.writeWhole(pg0, ch, 0, 5, 0xbb)
	c.writeWhole(pg0, ch, 6, core.BlocksPerChunk-6, 0xbb)
	bad := c.rotAt(m, ch, 5, 0)
	c.runFor(10_000_000)
	c.settle()
	if sc := st.ScrubStats(); sc.Passes == 0 {
		t.Fatalf("the scrub made no pass: %+v", sc)
	}
	if at := c.storedAt(m, ch, 5); at == bad || at == 0 || st.RepairStats().Repaired == 0 {
		t.Fatalf("the slot's block is stored at %d, bad at %d: %+v", at, bad, st.RepairStats())
	}
	if got := c.diskBlock(m, ch, 5); !bytes.Equal(got, bytes.Repeat([]byte{0xaa}, core.BlockSize)) {
		t.Fatalf("the repaired block holds % x...", got[:8])
	}
	if err := st.Index().Check(); err != nil {
		t.Fatal(err)
	}
	if err := st.CheckSlots(); err != nil {
		t.Fatal(err)
	}
	if seg := uint32(uint64(slot) / uint64(slotSeedGeometry.SegmentBlocks)); slices.Contains(st.Log().SlotsInUse(nil), slot) && !st.replayRemaps(seg) {
		t.Fatalf("slot %d, emptied by the repair, is still in use past the replay floor", slot)
	}
}

func TestABadBlockInAChunkSlotNoMemberHoldsIsListed(t *testing.T) {
	t.Parallel()
	set := sim.DefaultSettings()
	set.PoolBytes = 64 << 20
	edit := func(cfg *Config) {
		faultConfig(slotDisks)(cfg)
		scrubbing(4_000_000)(cfg)
	}
	c := newRClusterOnDisks(t, rtable(4, 2), sim.New(1, set), edit, slotSeedGeometry)
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 0, core.BlocksPerChunk, 0xaa)
	m := (c.primary(pg0) + 1) % 3
	var bad core.LBA
	for d := range 3 {
		if at := c.rotAt(d, ch, 5, 0); d == m {
			bad = at
		}
	}
	c.runFor(10_000_000)
	c.settle()
	if lost := c.reps[m].Store().Unrepaired(); len(lost) != 1 || lost[0].Block != 5 || lost[0].LBA != bad {
		t.Fatalf("a slot block no member holds whole: unrepaired %+v", lost)
	}
	if err := c.reps[m].Store().CheckSlots(); err != nil {
		t.Fatal(err)
	}
}

func TestAnUnreadableBlockRecoveryWroteIsRepaired(t *testing.T) {
	t.Parallel()
	c := newRClusterWith(t, rtable(4, 2), sim.New(1, sim.DefaultSettings()), scrubbing(20_000_000))
	a := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, a, 0, 1, 5)
	c.publish(c.next(func(t *Table) { mark(t, pg0, 3, MarkDown) }), true)
	c.writeWhole(pg0, a, 1, 1, 6)
	c.publish(c.next(func(t *Table) { mark(t, pg0, 3, MarkUp) }), true)
	c.runFor(RetryAfter)
	c.settle()
	if x := c.listed(2, a); x.ListedIn != 0 {
		t.Fatalf("disk 3 still lists the chunk: %+v", x)
	}
	e2, _ := c.reps[2].Store().Index().Lookup(testPool, a, 0)
	e0, _ := c.reps[0].Store().Index().Lookup(testPool, a, 0)
	if e0.Version == e2.Version {
		t.Fatalf("block 0 is at version %#x on both disk 1 and refilled disk 3", e0.Version)
	}
	bad := c.rotAt(2, a, 0, sim.FailIO)
	c.runFor(45_000_000)
	st := c.reps[2].Store()
	if at := c.storedAt(2, a, 0); at == bad || st.RepairStats().Unrepaired != 0 {
		t.Fatalf("the refilled member's unreadable block is still stored at %d: repair %+v, scrub %+v", at, st.RepairStats(), st.ScrubStats())
	}
	c.blockIs(2, a, 0, 5)
}

// A block whose record header cannot be read is repaired from a member holding it at its version.
func TestABlockWithAnUnreadableHeaderIsRepaired(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 2, 1, 0xaa)
	p := c.primary(pg0)
	e, _ := c.reps[p].Store().Index().Lookup(testPool, ch, 2)
	bad := e.BlockLBA(2)
	c.s.Node(uint32(p)).Disk(0).StickyBad(e.Header, e.Header, sim.FailIO)
	if got := c.readNow(pg0, ch, 2*core.BlockSize, core.BlockSize); !bytes.Equal(got, bytes.Repeat([]byte{0xaa}, core.BlockSize)) {
		t.Fatalf("the read of a block with an unreadable header answered % x...", got[:8])
	}
	c.settle()
	if at := c.storedAt(p, ch, 2); at == bad || at == 0 {
		t.Fatalf("the block is still stored at %d", at)
	}
}

// An unreadable block of a whole-chunk write in a chunk slot, its record header longer than one
// block, is fetched from another member by the header's checksum.
func TestAnUnreadableBlockInAChunkSlotIsFetched(t *testing.T) {
	t.Parallel()
	set := sim.DefaultSettings()
	set.PoolBytes = 64 << 20
	edit := func(cfg *Config) {
		faultConfig(slotDisks)(cfg)
		scrubbing(4_000_000)(cfg)
	}
	c := newRClusterOnDisks(t, rtable(4, 2), sim.New(1, set), edit, slotSeedGeometry)
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 0, core.BlocksPerChunk, 0xaa)
	m := (c.primary(pg0) + 1) % 3
	c.rotAt(m, ch, 5, sim.FailIO)
	c.runFor(10_000_000)
	c.settle()
	st := c.reps[m].Store()
	if sc := st.ScrubStats(); sc.Passes == 0 {
		t.Fatalf("the scrub made no pass: %+v", sc)
	}
	if io, _ := st.Errors(); io.N == 0 {
		t.Fatalf("the scrub never read the unreadable block: %+v", st.ScrubStats())
	}
	if lost := st.Unrepaired(); len(lost) != 0 {
		t.Fatalf("a slot block another member gave counts lost: %+v", lost)
	}
}

// Regression (finding E of the rot run): a member's block that went bad under a record logged
// since the last checkpoint made replay take the record as lost, so the member's store failed
// to open at its restart, losing the disk for one bad sector. The record replays and the scrub
// repairs the block from another member.
func TestABadBlockInTheReplayRangeIsRepairedAfterARestart(t *testing.T) {
	t.Parallel()
	geo, err := disklog.GeometryFor(diskBytes)
	if err != nil {
		t.Fatal(err)
	}
	for _, effect := range []sim.FaultEffect{sim.FailIO, sim.DamageRead} {
		r := seededSoleRunOn(t, 1, 3, 3, sim.DefaultSettings(), geo, scrubbing(20_000_000))
		c := r.c
		a, b := chunkIn(pg0, 1, 0), chunkIn(pg0, 1, 1)
		c.until(c.write(pg0, a, 0, bytes.Repeat([]byte{0xaa}, 4*core.BlockSize)))
		c.until(c.write(pg0, b, 0, bytes.Repeat([]byte{0xbb}, core.BlockSize)))
		c.settle()
		m := c.node(r.members()[1].Disk)
		bad := c.rotAt(m, a, 1, effect)
		c.s.CrashRandom(uint32(m))
		c.s.Restart(uint32(m))
		r.tick(45_000_000)
		st := c.reps[m].Store()
		if at := c.storedAt(m, a, 1); at == bad || at == 0 || st.RepairStats().Unrepaired != 0 {
			t.Fatalf("effect %d: the block is stored at %d (bad %d): repair %+v, store %v", effect, at, bad, st.RepairStats(), st.Err())
		}
		c.blockIs(m, a, 1, 0xaa)
	}
}

// lastRecordGoesBad writes v1 then v2 of a one-block chunk on a rep-2 PG, makes block 0 of v2
// bad with effect on the secondary, whose last record v2's is, crashes it with nothing in flight and restarts it. With otherDown the primary
// is then lost and declared. It fails the test if a read answers v1's bytes or, the primary
// up, the primary no longer holds v2.
func lastRecordGoesBad(t *testing.T, effect sim.FaultEffect, otherDown bool, plants replicaPlants) error {
	geo, err := disklog.GeometryFor(diskBytes)
	if err != nil {
		t.Fatal(err)
	}
	r := seededSoleRunOn(t, 1, 2, 3, sim.DefaultSettings(), geo, nil)
	c := r.c
	c.replicaPlants = plants
	for _, rep := range c.reps {
		rep.plant = plants
	}
	a := chunkIn(pg0, 1, 0)
	c.until(c.write(pg0, a, 0, bytes.Repeat([]byte{0xaa}, core.BlockSize)))
	c.settle()
	ms := r.members()
	p, s := ms[0].Disk, ms[1].Disk
	ns := c.node(s)
	id := c.write(pg0, a, 0, bytes.Repeat([]byte{0xcc}, core.BlockSize))
	if rp, ok := r.answered(id, 10_000_000); !ok || rp.Status != StatusOK {
		t.Fatalf("v2 answered %+v %v", rp, ok)
	}
	v := c.newest(c.node(p), a)
	c.rotAt(ns, a, 0, effect)
	c.s.Crash(uint32(ns), func(int, int, core.LBA) bool { return false })
	c.s.Restart(uint32(ns))
	r.tick(5_000_000)
	if otherDown {
		r.lose(p)
		r.tick(2_000_000)
		r.declare(t, p)
		r.tick(DegradedRefillAfter + 10_000_000)
	} else {
		r.tick(30_000_000)
		if got := c.newest(c.node(p), a); got < v {
			return fmt.Errorf("the primary rolled acknowledged v2 (%d) back to %d", v, got)
		}
	}
	if rp, data := r.read(a); rp.Status == StatusOK && data[0] != 0xcc {
		return fmt.Errorf("acknowledged v2 reads as % x... (status %d)", data[:4], rp.Status)
	}
	return nil
}

// The secondary's last record, acknowledged v2, has a block that fails its read at the restart.
// No header vouches for the record, so the member's recovery fails on the read error rather than
// drop it as a torn tail and report v1, which would make the primary roll v2 back.
func TestAnUnreadableBlockInAnAcknowledgedLastRecordLosesNoWrite(t *testing.T) {
	t.Parallel()
	for _, otherDown := range []bool{false, true} {
		t.Run(fmt.Sprintf("other down %v", otherDown), func(t *testing.T) {
			if err := lastRecordGoesBad(t, sim.FailIO, otherDown, replicaPlants{}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A victim the cleaner quarantined for a bad block holds nothing it cannot copy once read repair
// moved the block out, so a later pass cleans and frees it.
func TestAQuarantinedSegmentWhoseBadBlockWasRepairedIsFreed(t *testing.T) {
	h := primed(t)
	log := h.s.Log()
	h.freeEmpty()
	var bad uint32
	for _, v := range h.s.chooseVictims() {
		if u, stream := log.Usage(v); stream != disklog.Meta && u.Live > 0 {
			bad = v
			break
		}
	}
	lo := cleanGeo.LBA(bad, 0)
	var f BaseFetch
	for _, c := range []core.ChunkID{chunk(1), chunk(2)} {
		for b := range uint16(64) {
			if e, ok := h.s.Index().Lookup(testPool, c, b); ok && e.Header >= lo && e.Header < lo+core.LBA(cleanGeo.SegmentBlocks) && f.LBA == 0 {
				f = BaseFetch{Pool: testPool, Chunk: c, Block: b, Version: e.Version, LBA: e.BlockLBA(b)}
			}
		}
	}
	if f.LBA == 0 {
		t.Fatalf("no live block in victim %d", bad)
	}
	good := h.disk.Read(f.LBA, 1)
	h.inv.Off(invReads)
	corrupt := slices.Clone(good)
	corrupt[100] ^= 0xff
	h.disk.Put(f.LBA, corrupt)
	h.clean(100)
	if u, _ := log.Usage(bad); u.State != disklog.SegmentQuarantined {
		t.Fatalf("victim %d is %+v, stats %+v", bad, u, h.s.CleanStats())
	}
	buf, err := h.pool.Alloc(core.BlockSize)
	if err != nil {
		t.Fatal(err)
	}
	copy(h.pool.Bytes(buf), good)
	h.s.SupplyBase(&h.ctx, f, buf, nil, &h.out)
	h.take()
	h.settle()
	if e, _ := h.s.Index().Lookup(testPool, f.Chunk, f.Block); e.BlockLBA(f.Block) == f.LBA || h.s.RepairStats().Repaired != 1 {
		t.Fatalf("the repair left the block at %d: %+v", e.BlockLBA(f.Block), h.s.RepairStats())
	}
	for range 4 {
		h.clean(100)
	}
	if u, _ := log.Usage(bad); u.State != disklog.SegmentFree {
		t.Fatalf("the quarantined segment %d whose bad block was repaired is %+v, stats %+v", bad, u, h.s.CleanStats())
	}
}

// The same with a block that reads but fails its checksum: the disk cannot tell it from a torn
// tail, so the member must report its tail in doubt for peering to refill it, not roll v2 back.
func TestABadChecksumInAnAcknowledgedLastRecordLosesNoWrite(t *testing.T) {
	t.Parallel()
	for _, otherDown := range []bool{false, true} {
		t.Run(fmt.Sprintf("other down %v", otherDown), func(t *testing.T) {
			if err := lastRecordGoesBad(t, sim.DamageRead, otherDown, replicaPlants{}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// With forgetDoubt, the primary's peering counts the member's version in doubt as never logged and
// rolls the PG back to the version before it.
func TestForgetDoubtRollsAnAcknowledgedWriteBack(t *testing.T) {
	t.Parallel()
	if err := lastRecordGoesBad(t, sim.DamageRead, false, replicaPlants{forgetDoubt: true}); err == nil {
		t.Fatal("the planted bug kept the version in doubt")
	}
}

// Review blocker: the secondary's copy of acknowledged v2 rots in its last record while the
// primary, the one member holding v2 whole, is cut off. The secondary restarts with v2 in doubt
// and the PG peers without the primary, so no reached member holds v2 whole. Dropping v2 then
// loses an acknowledged write the primary still holds: a read must not answer v1, while the
// primary is down or once it is back.
func TestAVersionInDoubtWhoseWholeHolderIsDownIsNotDropped(t *testing.T) {
	t.Parallel()
	if err := wholeHolderDown(t, replicaPlants{}); err != nil {
		t.Fatal(err)
	}
}

// With doubtReachedOnly, peering without the primary finds v2 whole on no reached member and drops it.
func TestDoubtReachedOnlyDropsAVersionItsDownHolderHolds(t *testing.T) {
	t.Parallel()
	if err := wholeHolderDown(t, replicaPlants{doubtReachedOnly: true}); err == nil {
		t.Fatal("the planted bug kept the version in doubt")
	}
}

// wholeHolderDown rots the secondary's copy of acknowledged v2 and restarts it while the primary, v2's other whole copy,
// is down, then brings the primary back, and reports a read that answers other than v2 once it may.
func wholeHolderDown(t *testing.T, plants replicaPlants) error {
	geo, err := disklog.GeometryFor(diskBytes)
	if err != nil {
		t.Fatal(err)
	}
	r := seededSoleRunOn(t, 1, 2, 3, sim.DefaultSettings(), geo, nil)
	c := r.c
	c.replicaPlants = plants
	for _, rep := range c.reps {
		rep.plant = plants
	}
	a := chunkIn(pg0, 1, 0)
	c.until(c.write(pg0, a, 0, bytes.Repeat([]byte{0xaa}, core.BlockSize)))
	c.settle()
	ms := r.members()
	p, s := ms[0].Disk, ms[1].Disk
	ns, np := uint32(c.node(s)), uint32(c.node(p))
	id := c.write(pg0, a, 0, bytes.Repeat([]byte{0xcc}, core.BlockSize))
	if rp, ok := r.answered(id, 10_000_000); !ok || rp.Status != StatusOK {
		t.Fatalf("v2 answered %+v %v", rp, ok)
	}
	c.rotAt(int(ns), a, 0, sim.DamageRead)
	for o := range uint32(len(c.reps)) + 2 {
		if o != ns {
			c.s.Partition(ns, o, false)
		}
	}
	c.s.Crash(ns, func(int, int, core.LBA) bool { return false })
	c.s.Restart(ns)
	r.lose(p)
	r.tick(500_000)
	for o := range uint32(len(c.reps)) + 2 {
		if o != ns && o != np {
			c.s.Heal(ns, o)
		}
	}
	r.tick(DegradedRefillAfter + 10_000_000)
	if rp, data := r.read(a); rp.Status == StatusOK && data[0] != 0xcc {
		return fmt.Errorf("with the primary down, acknowledged v2 reads as % x...", data[:4])
	}
	r.back(p)
	r.tick(60_000_000)
	if rp, data := r.read(a); rp.Status != StatusOK || data[0] != 0xcc {
		return fmt.Errorf("with the primary back, acknowledged v2 reads as % x... (status %d)", data[:min(4, len(data))], rp.Status)
	}
	return nil
}
