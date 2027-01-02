package chunkstore

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A gated write its PG never decides held the replay floor at its LSN, so the cleaner could free
// nothing written after it and overwrites of other chunks failed with NoSpace once the disk had
// filled. Re-logged once it lags a replay window, it lets the floor pass; a restart still holds it
// undecided, and the next decision maps it.
func TestAnUndecidedGatedWriteDoesNotStallTheCleanerIntoNoSpace(t *testing.T) {
	t.Parallel()
	geo := disklog.Geometry{SegmentBlocks: 64, SegmentCount: 96}
	cfg := testConfig()
	cfg.Log.MaxReplayBytes = 8 * uint64(geo.SegmentBlocks) * core.BlockSize
	cfg.Log.CompactionStepBytes = core.BlockSize
	cfg.Log.NoReserve, cfg.Log.Reserve = false, cfg.formulaReserve(geo.SegmentBlocks)
	cfg.CleanFree = 4
	h := newHarnessOn(t, cfg, geo)
	h.inv.Off(invReads)
	z := chunk(3)
	h.sync(h.persist(0, 1, 2, nil))
	h.gated(z, 0, fill(2*core.BlockSize, 0x5a), 2)
	h.settle()
	v := h.s.Newest(testPool, z)
	r := core.NewRand(7)
	const n = 4
	for i := range int(geo.SegmentCount*geo.SegmentBlocks) / (n + 1) * 4 {
		data := make([]byte, n*core.BlockSize)
		r.Fill(data)
		id := h.write(chunk(1+uint32(r.Below(2))), uint32(r.Below(16))*n*core.BlockSize, data, 0)
		h.settle()
		if err := h.reply(id).Err; err != nil {
			t.Fatalf("write %d with the gated write undecided: %v", i, err)
		}
	}
	if f := h.s.ReplayFloor(); !f.Held || !f.Gated || f.LagBytes >= 2*f.WindowBytes {
		t.Fatalf("replay floor %+v: the gated write lags past two windows", f)
	}
	h.inv.Off(invReplay)
	restart(h)
	if g := h.s.Gated(testPool, 1); g[0] != 1 {
		t.Fatalf("after the restart PG 0 holds %v gated writes, want 1", g)
	}
	h.sync(h.persist(0, 1, 3, nil))
	h.settleChunk(z, v)
	if got := h.readNow(z, 0, 2*core.BlockSize); !bytes.Equal(got, fill(2*core.BlockSize, 0x5a)) {
		t.Fatalf("the decided write reads %x", got[:8])
	}
}

// Held writes that share a record are each logged again from their own place in it, with their own checksums.
func TestHeldWritesOfOneRecordAreEachLoggedAgain(t *testing.T) {
	t.Parallel()
	h := newHarnessOn(t, relogConfig(8), relogGeometry)
	h.inv.Off(invReads)
	h.sync(h.persist(0, 1, 2, nil))
	chunks := []core.ChunkID{chunk(3), chunk(4)}
	h.write(chunk(1), 0, fill(core.BlockSize, 1), 0)
	for i, c := range chunks {
		h.gated(c, 0, fill(2*core.BlockSize, 0x5a+byte(i)), 2)
	}
	h.settle()
	second := uint64(0)
	for i := range h.s.ops {
		for _, it := range h.s.ops[i].items {
			if it.entry.Chunk == chunks[1] && it.payload > 0 {
				second = it.lsn
			}
		}
	}
	if second == 0 {
		t.Fatal("the two writes share no record")
	}
	for i := 0; h.s.Log().ReplayFloor() <= second; i++ {
		if i == 4000 {
			t.Fatalf("replay floor %+v: a write of the record at LSN %d was never logged again", h.s.ReplayFloor(), second)
		}
		h.sync(h.write(chunk(1), 0, fill(4*core.BlockSize, byte(i)), 0))
	}
	h.inv.Off(invReplay)
	restart(h)
	v := []uint64{h.s.Newest(testPool, chunks[0]), h.s.Newest(testPool, chunks[1])}
	h.sync(h.persist(0, 1, 3, nil))
	for i, c := range chunks {
		h.settleChunk(c, v[i])
		if got := h.readNow(c, 0, 2*core.BlockSize); !bytes.Equal(got, fill(2*core.BlockSize, 0x5a+byte(i))) {
			t.Fatalf("write %d reads %x", i, got[:8])
		}
	}
}

// A member's slot write that replay holds is logged again by its header alone, once it lags a
// replay window: a restart before the floor passes the first header replays both and holds one
// copy, its slot pinned once, and the decision maps the chunk from its slot.
func TestAHeldSlotWriteIsLoggedAgainByItsHeader(t *testing.T) {
	t.Parallel()
	cfg := testConfig()
	cfg.Log.MaxReplayBytes = 256 * core.BlockSize
	h := newHarnessOn(t, cfg, slotGeometry)
	h.inv.Off(invReads)
	h.inv.Off(invReplay)
	z := chunk(2)
	h.sync(h.persist(0, 1, 2, nil))
	v := MakeVersion(2, 1)
	h.sync(h.memberWrite(z, 0, core.BlocksPerChunk, v, 0x5a))
	restart(h)
	first := oldestHeld(h.s)
	if first == nil || first.entry.Kind != disklog.EntrySlot {
		t.Fatalf("replay holds %+v, not the slot write", first)
	}
	at := first.lsn
	for i := 0; oldestHeld(h.s).lsn == at; i++ {
		if i == 200 {
			t.Fatal("the held slot write was never logged again")
		}
		h.sync(h.write(chunk(1), 0, fill(4*core.BlockSize, byte(i)), 0))
	}
	again := oldestHeld(h.s).lsn
	if seg := uint64(oldestHeld(h.s).lba) / uint64(slotGeometry.SegmentBlocks); seg != uint64(first.lba)/uint64(slotGeometry.SegmentBlocks) {
		t.Fatalf("the header was logged again in segment %d, not beside the first in the slot lane's", seg)
	}
	if floor := h.s.Log().ReplayFloor(); floor >= at {
		t.Fatalf("the replay floor %d passed the first header at LSN %d", floor, at)
	}
	restart(h)
	held := oldestHeld(h.s)
	if held == nil || held.lsn != again || len(h.s.Unsettled(nil)) != 1 {
		t.Fatalf("replay holds %+v, want the header logged again at LSN %d alone", held, again)
	}
	for _, o := range h.s.ops {
		if o.req.Gated && len(o.items) != 1 {
			t.Fatalf("the held op has %d items", len(o.items))
		}
	}
	h.sync(h.persist(0, 1, 3, nil))
	h.settleChunk(z, v)
	if got := h.readNow(z, 0, core.ChunkSize); !bytes.Equal(got, fill(core.ChunkSize, 0x5a)) {
		t.Fatalf("the decided slot write reads %x", got[:8])
	}
	h.checkSlots()
}

// PG 0's primary, on a small disk, logs a gated write that its members, cut off, never take, and
// they are marked down: below min_live, PG 0 never decides it. The disk's other PG takes three
// disks' worth of writes, its log re-logging the held write so the cleaner keeps freeing room.
func TestAGatedWriteOfAPGBelowMinLiveDoesNotStallTheCleaner(t *testing.T) {
	t.Parallel()
	p := PoolTable{ID: testPool, Replicas: 3, MinLive: 2}
	for i := range uint32(4) {
		ms := []Member{{Disk: 1}, {Disk: 4}, {Disk: 5}}
		if i == 0 {
			ms = []Member{{Disk: 1}, {Disk: 2}, {Disk: 3}}
		}
		p.PGs = append(p.PGs, PGEntry{Members: ms, Interval: 1})
	}
	geo, err := disklog.GeometryFor(diskBytes)
	if err != nil {
		t.Fatal(err)
	}
	small := disklog.Geometry{SegmentBlocks: smallSegmentBlocks, SegmentCount: smallDiskSegments}
	c := newRClusterOnDisks(t, Table{Epoch: 1, Pools: []PoolTable{p}}, sim.New(1, sim.DefaultSettings()), faultConfig(smallMember), small, geo)
	st := c.reps[c.node(1)].Store()
	c.s.Partition(uint32(c.node(1)), uint32(c.node(2)), false)
	c.s.Partition(uint32(c.node(1)), uint32(c.node(3)), false)
	c.write(pg0, chunkIn(pg0, 4, 0), 0, fill(core.BlockSize, 0x5a))
	c.runFor(100_000)
	c.publish(c.next(func(t *Table) {
		mark(t, pg0, 2, MarkDown)
		mark(t, pg0, 3, MarkDown)
	}), true)
	if g := st.Gated(testPool, 4); g[0] != 1 {
		t.Fatalf("disk 1 holds %v gated writes, want PG 0's one", g)
	}
	pg1 := core.PGID{Pool: testPool, Index: 1}
	for i := range 3 * smallDiskSegments * smallSegmentBlocks / fullWriteBlocks {
		w := c.write(pg1, chunkIn(pg1, 4, 0), uint32(i%fullWrites)*fullWriteBlocks*core.BlockSize, fill(fullWriteBlocks*core.BlockSize, byte(i)))
		c.until(w)
		if rp := c.reply(w); rp.Status != StatusOK {
			t.Fatalf("write %d to PG 1 with PG 0 below min_live: %+v", i, rp)
		}
	}
	if f := st.ReplayFloor(); !f.Gated || f.LagBytes >= 2*f.WindowBytes || st.Gated(testPool, 4)[0] != 1 {
		t.Fatalf("disk 1's replay floor %+v", f)
	}
}

// Two gated writes of one chunk, the newer written less than a window after the older: the older is
// logged again first, and a restart whose manifest replays past its first record but from before
// the newer's reads the newer version before the older's new copy. The chunk's newest version must
// still be the newer one, and the decision keeping it must read the newer write's data.
func TestReplayKeepsHeldVersionsInOrderAfterTheOlderIsLoggedAgain(t *testing.T) {
	t.Parallel()
	geo := disklog.Geometry{SegmentBlocks: 64, SegmentCount: 96}
	cfg := testConfig()
	cfg.Log.MaxReplayBytes = 8 * uint64(geo.SegmentBlocks) * core.BlockSize
	cfg.Log.CompactionStepBytes = core.BlockSize
	cfg.Log.NoReserve, cfg.Log.Reserve = false, cfg.formulaReserve(geo.SegmentBlocks)
	cfg.CleanFree = 4
	h := newHarnessOn(t, cfg, geo)
	h.inv.Off(invReads)
	h.inv.Off(invReplay)
	z := chunk(3)
	h.sync(h.persist(0, 1, 2, nil))
	r := core.NewRand(7)
	other := func(i int) {
		data := make([]byte, 4*core.BlockSize)
		r.Fill(data)
		h.sync(h.write(chunk(1+uint32(r.Below(2))), uint32(r.Below(16))*4*core.BlockSize, data, 0))
	}
	for i := range 77 {
		other(i)
	}
	h.gated(z, 0, fill(2*core.BlockSize, 0x11), 2)
	h.settle()
	v1 := h.s.Newest(testPool, z)
	for i := range 100 {
		other(i)
	}
	h.gated(z, 0, fill(2*core.BlockSize, 0x22), 2)
	h.settle()
	v2 := h.s.Newest(testPool, z)
	if v2 <= v1 {
		t.Fatalf("v2 %x not past v1 %x", v2, v1)
	}
	first := oldestHeld(h.s).lsn
	for i := 0; oldestHeld(h.s).entry.Version == v1; i++ {
		if i == 400 {
			t.Fatal("the older gated write was never logged again")
		}
		other(i)
	}
	second := oldestHeld(h.s).lsn
	for i := 0; h.s.Log().ReplayFloor() < first; i++ {
		if oldestHeld(h.s).lsn != second {
			t.Fatalf("the newer gated write was logged again after %d writes, before a manifest replayed past %d (newest %d)", i, first, h.s.Log().NewestReplay())
		}
		other(i)
	}
	restart(h)
	if got := h.s.Newest(testPool, z); got != v2 {
		t.Errorf("after the restart the chunk's newest version is %x, want %x", got, v2)
	}
	h.sync(h.persist(0, 1, 3, nil))
	h.settleChunk(z, v2)
	if got := h.readNow(z, 0, 2*core.BlockSize); !bytes.Equal(got, fill(2*core.BlockSize, 0x22)) {
		t.Fatalf("the decision kept %x, but the chunk reads %x", v2, got[:8])
	}
}

// Undecided gated writes that together pass a replay window lag it again behind their own new
// copies, so logging them again must not feed itself: with no other write, the store settles and
// logs nothing more.
func TestHeldWritesOverAWindowAreNotLoggedAgainForever(t *testing.T) {
	t.Parallel()
	geo := disklog.Geometry{SegmentBlocks: 64, SegmentCount: 96}
	cfg := testConfig()
	cfg.Log.MaxReplayBytes = 8 * uint64(geo.SegmentBlocks) * core.BlockSize
	cfg.Log.CompactionStepBytes = core.BlockSize
	cfg.Log.NoReserve, cfg.Log.Reserve = false, cfg.formulaReserve(geo.SegmentBlocks)
	cfg.CleanFree = 4
	h := newHarnessOn(t, cfg, geo)
	h.inv.Off(invReads)
	h.sync(h.persist(0, 1, 2, nil))
	for i := range 48 {
		h.gated(chunk(10+uint32(i)), 0, fill(16*core.BlockSize, byte(i)), 2)
		h.settle()
	}
	idle := h.s.Log().DurableBytes()
	for range 10 {
		h.readNow(chunk(10), 0, core.BlockSize)
	}
	if n := h.s.Log().DurableBytes() - idle; n != 0 {
		t.Fatalf("the store logged %d bytes while idle", n)
	}
	oldest := oldestHeld(h.s).lsn
	for i := range 48 {
		h.write(chunk(100), 0, fill(16*core.BlockSize, byte(i)), 2)
		h.settle()
	}
	if f := h.s.ReplayFloor(); oldestHeld(h.s).lsn != oldest || f.LagBytes < f.WindowBytes {
		t.Fatalf("held blocks past a window were logged again or the floor shows no lag: %+v", f)
	}
}

func oldestHeld(s *Store) *item {
	it, _ := s.oldestHeld()
	return it
}

// A held write whose record fails to read or decode when the store goes to log it again (its
// blocks or its header unreadable, or its header damaged) is tried again after half a window, then
// a window, doubling: three reads over three windows of other writes, not one every quarter window.
// The floor stays held and says why, and the PG's decision still maps the write, whose read then
// asks the PG's other members for any block it cannot verify, as read repair does.
func TestAHeldWriteWhoseRecordFailsToReadIsNotReadAgainEachQuarterWindow(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name         string
		header, fail bool
	}{{"blocks unreadable", false, true}, {"header unreadable", true, true}, {"header damaged", true, false}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			geo := disklog.Geometry{SegmentBlocks: 64, SegmentCount: 96}
			cfg := testConfig()
			cfg.Log.MaxReplayBytes = 8 * uint64(geo.SegmentBlocks) * core.BlockSize
			cfg.Log.CompactionStepBytes = core.BlockSize
			cfg.Log.NoReserve, cfg.Log.Reserve = false, cfg.formulaReserve(geo.SegmentBlocks)
			cfg.CleanFree = 4
			h := newHarnessOn(t, cfg, geo)
			h.inv.Off(invReads)
			z := chunk(3)
			h.sync(h.persist(0, 1, 2, nil))
			h.gated(z, 0, fill(2*core.BlockSize, 0x5a), 2)
			h.settle()
			v := h.s.Newest(testPool, z)
			it := oldestHeld(h.s)
			at := it.lba + core.LBA(it.headerBlocks) + core.LBA(it.payload/core.BlockSize)
			if c.header {
				at = it.lba
			}
			if !c.fail {
				disklogtest.RotHeader(h.disk, at, 100, 1)
			}
			reads := 0
			h.disk.Inject(sim.Fault{Effect: sim.FailIO, When: func(op sim.DiskOp, _ *core.Rand) bool {
				hit := op.Kind == core.ActDiskRead && op.LBA == at
				if hit {
					reads++
				}
				return hit && c.fail
			}})
			r := core.NewRand(7)
			for i := range 3 * int(cfg.Log.MaxReplayBytes) / (4 * core.BlockSize) {
				data := make([]byte, 4*core.BlockSize)
				r.Fill(data)
				id := h.write(chunk(1+uint32(r.Below(2))), uint32(r.Below(16))*4*core.BlockSize, data, 0)
				h.settle()
				if err := h.reply(id).Err; err != nil {
					t.Fatalf("write %d: %v", i, err)
				}
			}
			if f := h.s.ReplayFloor(); reads != 3 || !f.Held || !f.Unreadable || f.LagBytes < 2*f.WindowBytes {
				t.Fatalf("the held write's record was read %d times, floor %+v", reads, f)
			}
			h.sync(h.persist(0, 1, 3, nil))
			h.settleChunk(z, v)
			if f := h.s.ReplayFloor(); f.Held {
				t.Fatalf("the decided write still holds the floor: %+v", f)
			}
			id := h.read(z, 0, 2*core.BlockSize)
			h.settle()
			if err := h.reply(id).Err; err == nil || len(h.bases) != 2 || h.bases[0].Chunk != z || h.bases[0].Version != v {
				t.Fatalf("the read of the decided write answered %v and asked for %+v", err, h.bases)
			}
		})
	}
}

// A held write is logged again only once it lags a replay window, so a disk whose room outside the
// reserve, clean_free aside, is under one window fills before its first relog. Over disks of 16 MiB
// to 64 TiB: the default window, scaled as a node scales it, leaves one on every disk of 256 MiB or
// more, the smallest the defaults fit, with no check needed; at windows of 1 MiB to 1 GiB left
// unscaled, roomForReserve accepts only disks that leave one (a mutant that lets it accept a disk
// with an eighth of its need fails here).
func TestEveryAcceptedDiskHoldsAReplayWindowOutsideItsReserve(t *testing.T) {
	t.Parallel()
	checked := 0
	holds := func(cfg Config, size uint64, g disklog.Geometry) {
		checked++
		room, _ := logRoom(cfg, g)
		if seg := g.SegmentBytes(); room*seg < cfg.Log.MaxReplayBytes+uint64(cfg.cleanFree())*seg {
			t.Errorf("a %d MiB disk at a %d MiB window keeps %d segments of %d KiB outside its reserve", size>>20, cfg.Log.MaxReplayBytes>>20, room, seg>>10)
		}
	}
	for _, w := range []uint64{0, 1 << 20, 16 << 20, 256 << 20, 1 << 30} {
		for size := uint64(16 << 20); size <= 64<<40; size += size / 16 &^ (core.BlockSize - 1) {
			g, err := disklog.GeometryFor(size)
			if err != nil {
				continue
			}
			cfg := Config{Log: disklog.DefaultConfig()}
			if w == 0 {
				if cfg.Log = cfg.Log.ScaledTo(size); size >= 256<<20 {
					holds(cfg, size, g)
				}
				continue
			}
			cfg.Log.MaxReplayBytes = w
			if roomForReserve(cfg, g) == nil {
				holds(cfg, size, g)
			}
		}
	}
	if checked < 900 {
		t.Fatalf("only %d disks checked", checked)
	}
}

// A member write ordered behind the versions replay held past its PG's newest decision waits to be
// mapped, its block durable and counted live, which CheckUsage allows and the harness's exact count
// does not, until peering settles the held ones: then it maps and the counts agree again. A cluster
// reaches the wait only while the PG stays in the interval of the held versions; a replica settles
// them as the decision that ends it is persisted (TestARestartedMemberAnswersPeeringWithAWriteBehindItsGatedOnes).
func TestAWriteBehindHeldVersionsIsCountedLiveUntilTheyAreSettled(t *testing.T) {
	h := newRecoveryHarness(t)
	a := chunkIn(pg0, 2, 0)
	h.changed = true
	h.sync(h.persist(0, 2, 4, nil))
	for i := uint32(1); i < 4; i++ {
		h.sync(h.memberWrite(a, uint16(i), 1, MakeVersion(5, i), byte(i)))
	}
	restart(h)
	if got := chunksOf(h.s.Unsettled(nil)); !slices.Equal(got, []core.ChunkID{a}) {
		t.Fatalf("replay left %v gated, want the chunk", got)
	}
	h.inv.Off(invUsage)
	h.inv.Off(invPools)
	h.inv.Off(invReads)
	id := h.memberWrite(a, 4, 1, MakeVersion(5, 4), 4)
	h.settle()
	if _, ok := h.replies[id]; ok {
		t.Fatal("the write behind the held versions was answered before they settled")
	}
	if err := h.s.CheckUsage(); err != nil {
		t.Fatal(err)
	}
	if h.usageErr() == nil {
		t.Fatal("the waiting write's block is not counted live: no test of the wait")
	}
	h.inv.On(invUsage)
	h.inv.On(invPools)
	h.settleChunk(a, h.s.Settled(testPool, a))
	h.settle()
	if r := h.reply(id); r.Err != nil {
		t.Fatalf("the write behind the held versions: %v", r.Err)
	}
	if x, ok := h.s.Index().Lookup(testPool, a, 4); !ok || x.Version != MakeVersion(5, 4) {
		t.Fatalf("block 4 maps %+v, %v", x, ok)
	}
}
