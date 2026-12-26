package chunkstore

import (
	"bytes"
	"errors"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/lsm"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// leftRun is a rep2 PG that drained a member to a third disk with Z written once the move's interval recovered, so the
// leaving member logged Z; that member crashed, the table removing it was published, and it restarted, its replay gating Z.
type leftRun struct {
	*soleRun
	ch      core.ChunkID
	z       uint64
	leaving uint32
	n       int
}

// newLeftRun builds a leftRun; the restarted member's first table is the one removing it, which still names it in the
// interval the move ran in, its last activated.
func newLeftRun(t *testing.T, seed uint64, plant func(*replicaPlants)) *leftRun {
	return newLeftRunWith(t, seed, plant, nil)
}

// newLeftRunWith is newLeftRun with each store's configuration changed by edit.
func newLeftRunWith(t *testing.T, seed uint64, plant func(*replicaPlants), edit func(*Config)) *leftRun {
	set := sim.DefaultSettings()
	set.PoolBytes = 64 << 20
	r := seededSoleRunOn(t, seed, 2, 3, set, slotSeedGeometry, edit)
	c := r.c
	plantAll(c, plant)
	ms := r.members()
	l := &leftRun{soleRun: r, ch: chunkIn(pg0, 1, 0), leaving: ms[1].Disk, n: c.node(ms[1].Disk)}
	r.a.moves = true
	r.a.drain[l.leaving] = true
	r.publish()
	if ms = r.members(); len(ms) != 3 {
		t.Fatalf("seed %d: no move: members %v", seed, ms)
	}
	c.untilActive()
	c.settle()
	_, e := c.table.entry(pg0)
	if !slices.ContainsFunc(c.recovered, func(f PGReport) bool { return f.Interval == e.Interval }) {
		t.Fatalf("seed %d: interval %d not reported recovered: %+v", seed, e.Interval, c.recovered)
	}
	id := c.write(pg0, l.ch, 0, bytes.Repeat([]byte{0x33}, core.ChunkSize))
	c.until(id)
	l.z = c.reply(id).Version
	c.settle()
	if got := c.listed(l.n, l.ch); got.Version != l.z {
		t.Fatalf("seed %d: the leaving member holds %+v, not Z %#x", seed, got, l.z)
	}
	c.s.CrashRandom(uint32(l.n))
	r.isolated[l.leaving] = true
	r.publish()
	_, e = c.table.entry(pg0)
	if slices.ContainsFunc(e.Members, func(m Member) bool { return m.Disk == l.leaving }) ||
		!slices.ContainsFunc(e.Past, func(p PastInterval) bool {
			return slices.ContainsFunc(p.Members, func(m Member) bool { return m.Disk == l.leaving })
		}) {
		t.Fatalf("seed %d: the table does not name the leaving disk in a past interval alone: %+v", seed, e)
	}
	c.s.Restart(uint32(l.n))
	delete(r.isolated, l.leaving)
	c.runFor(1_000_000)
	return l
}

// gated is the restarted member's store and the LSN and segment of the oldest record of a version it keeps gated, 0 for none.
func (l *leftRun) gated() (*Store, uint64, uint32) {
	st := l.c.reps[l.n].Store()
	at, seg := heldRecord(st)
	return st, at, seg
}

// heldRecord is the LSN and segment of the oldest record of a version st keeps gated, 0 for none.
func heldRecord(st *Store) (uint64, uint32) {
	oldest, seg := uint64(0), uint32(0)
	for i := range st.ops {
		if o := &st.ops[i]; o.kind != 0 && o.req.Gated && !o.dropped {
			for j := range o.items {
				if it := &o.items[j]; it.state == itemDurable && (oldest == 0 || it.lsn < oldest) {
					oldest, seg = it.lsn, uint32(uint64(it.lba)/uint64(st.sb.SegmentBlocks))
				}
			}
		}
	}
	return oldest, seg
}

// A leaving member down when its move completes and then restarted keeps Z, a whole chunk in a slot, gated while a table
// names it in an interval since the last activated one, which peering may still reach: Z holds the replay point short of
// its record, so its segment from the cleaner, and pins its slot. Once the interval without the member activates and a
// table names it in none, it drops Z, which holds neither any more. A restart before the disk's next checkpoints would hold Z again, so
// the slot waits for them, and only for them.
func TestALeftMemberDropsItsGatedWritesOnceNoIntervalNamesIt(t *testing.T) {
	t.Parallel()
	for seed := uint64(1); seed <= 3; seed++ {
		l := newLeftRun(t, seed, noPlant)
		st, at, seg := l.gated()
		u, _ := st.Log().Usage(seg)
		if !slices.Contains(chunksOf(st.Unsettled(nil)), l.ch) || at == 0 || len(st.pinned) == 0 || len(st.Log().SlotsInUse(nil)) != 1 {
			t.Fatalf("seed %d: replay did not gate Z in a slot, or the first table dropped it: %v gated, %v pinned", seed, chunksOf(st.Unsettled(nil)), st.pinned)
		}
		if st.replayPoint() >= at || u.Newest <= st.replayPoint() {
			t.Fatalf("seed %d: replay point %d past gated Z at LSN %d in segment %+v", seed, st.replayPoint(), at, u)
		}
		l.tick(10_000_000)
		_, e := l.c.table.entry(pg0)
		if l.c.reps[l.n].names(pg0) || len(e.Past) != 0 {
			t.Fatalf("seed %d: the table still names the left disk: %+v", seed, e)
		}
		st, left, _ := l.gated()
		u, _ = st.Log().Usage(seg)
		if got := chunksOf(st.Unsettled(nil)); len(got) != 0 || left != 0 || len(st.pinned) != 0 {
			t.Fatalf("seed %d: the left member keeps %v gated, %v pinned", seed, got, st.pinned)
		}
		if got := st.replayPoint(); got < at || u.Newest > got {
			t.Fatalf("seed %d: replay point %d short of dropped Z at LSN %d in segment %+v", seed, got, at, u)
		}
		if got := st.Log().SlotsInUse(nil); len(got) != 1 || !st.replayRemaps(uint32(uint64(got[0])/uint64(st.sb.SegmentBlocks))) {
			t.Fatalf("seed %d: chunk slots %v in use, want Z's until the replay floor passes it", seed, got)
		}
	}
}

func TestALeftMemberThatNeverSettlesKeepsItsGatedWrites(t *testing.T) {
	t.Parallel()
	l := newLeftRun(t, 1, func(p *replicaPlants) { p.leftNeverSettles = true })
	l.tick(10_000_000)
	if st, at, _ := l.gated(); !slices.Contains(chunksOf(st.Unsettled(nil)), l.ch) || st.replayPoint() >= at {
		t.Fatalf("leftNeverSettles: the left member keeps %v gated, replay point %d, Z at %d", chunksOf(st.Unsettled(nil)), st.replayPoint(), at)
	}
}

// The store's half of a left PG's drop: a version Z of the interval the disk last decided, replayed gated, holds the
// replay point short of its record and that record's segment from the cleaner. Settled to nothing, as a replica drops a
// left PG's gated writes, Z holds neither: once later writes roll its segment closed and a checkpoint names a replay
// point past it, the cleaner frees the segment.
func TestADroppedGatedWriteLeavesItsSegmentToTheCleaner(t *testing.T) {
	t.Parallel()
	h := newHarness(t, cleanConfig())
	h.oracle = sim.NewOracle[writtenRecord](0, newStoreModel())
	z := chunk(2)
	h.persist(0, 1, 2, nil)
	h.sync(h.memberWrite(z, 0, 4, MakeVersion(2, 1), 0x7e))
	restart(h)
	at, seg := heldRecord(h.s)
	if !slices.Contains(chunksOf(h.s.Unsettled(nil)), z) || h.s.replayPoint() >= at {
		t.Fatalf("replay left %v gated, replay point %d, Z at LSN %d", chunksOf(h.s.Unsettled(nil)), h.s.replayPoint(), at)
	}
	h.settleChunk(z, 0)
	if got := chunksOf(h.s.Unsettled(nil)); len(got) != 0 || h.s.replayPoint() < at {
		t.Fatalf("dropped Z: %v gated, replay point %d, Z at LSN %d", got, h.s.replayPoint(), at)
	}
	for i := range 300 {
		h.sync(h.write(chunk(1), 0, fill(64*core.BlockSize, byte(i)), 0))
	}
	h.clean(h.s.Log().FreeOutsideReserve() + 1)
	if u, _ := h.s.Log().Usage(seg); u.State != disklog.SegmentFree {
		t.Fatalf("segment %d of dropped Z's record is %+v, cleanable %v", seg, u, h.s.Log().Cleanable(seg))
	}
	h.holds()
}

// leftDropRestart is issue #326's disk: it persisted decision 2 and holds X, acknowledged at 2.1; as interval 3's leaving
// primary it logs Y, its own gated write past the table that removes it, which no other member logs and interval 4
// drops. Once a table names it in no interval since the last activated one, it drops Y as a replica drops a left PG's
// gated writes. Put back into the PG, it persists decision 5 listing nothing and restarts. It returns what the disk then
// reports of the chunk to peering, and X and Y.
func leftDropRestart(t *testing.T, plant bool) (ChunkPeer, uint64, uint64) {
	h := newHarness(t, testConfig())
	h.s.plant.leftDropInMemory = plant
	if plant {
		h.inv.Off(invReplay)
	}
	z := chunk(2)
	h.persist(0, 1, 2, nil)
	x := h.sync(h.memberWrite(z, 0, 4, MakeVersion(2, 1), 0x11))
	h.gated(z, 0, fill(4*core.BlockSize, 0x77), 3)
	h.settle()
	y := h.s.Newest(testPool, z)
	if err := h.s.DropLeft(&h.ctx, testPool, z, &h.out); err != nil {
		t.Fatal(err)
	}
	h.take()
	h.sync(h.persist(0, 1, 5, nil))
	restart(h)
	got, _ := h.peerState(0, 1)
	i := slices.IndexFunc(got, func(p ChunkPeer) bool { return p.Chunk == z })
	if i < 0 || y <= x {
		t.Fatalf("the disk reports %+v; X %#x, Y %#x", got, x, y)
	}
	return got[i], x, y
}

// A left disk's drop of a gated write holds across a restart after the disk, put back into the PG, persisted a later
// decision listing nothing of the chunk: the disk reports the version it holds below the write, as peering's keep rule
// expects of a member that persisted a decision and lists nothing (#326).
func TestALeftDropStaysDroppedOnceTheDiskPersistsALaterDecision(t *testing.T) {
	t.Parallel()
	if got, x, y := leftDropRestart(t, false); got.Whole != x || got.Logged >= y {
		t.Fatalf("after the restart the disk reports %+v: the dropped write %#x came back over X %#x", got, y, x)
	}
}

// With the drop in memory alone, replay settles Y at decision 5's marker, which lists nothing of the chunk, as the
// newest version the disk holds whole, and rebuilds an index other than the one the store held.
func TestALeftDropInMemoryRevivesTheDroppedWrite(t *testing.T) {
	t.Parallel()
	if got, _, y := leftDropRestart(t, true); got.Whole != y {
		t.Fatalf("leftDropInMemory: the disk reports %+v, not the dropped write %#x", got, y)
	}
}

// A rebuild of the left member's index after the drop replays Z and gates it again, as a restart would; with the table
// unchanged, the replica drops it again.
func TestALeftMemberDropsItsGatedWritesAgainAfterARebuild(t *testing.T) {
	t.Parallel()
	l := newLeftRun(t, 1, noPlant)
	l.tick(10_000_000)
	if st, _, _ := l.gated(); len(chunksOf(st.Unsettled(nil))) != 0 {
		t.Fatalf("the left member keeps %v gated before the rebuild", chunksOf(st.Unsettled(nil)))
	}
	epoch := l.c.table.Epoch
	l.c.call(l.n, func(ctx *core.Context, rep *Replica, out *ReplicaOutput) {
		rep.st.indexBroken(ctx, lsm.ErrCheck, &rep.sout)
		rep.st.pump(ctx, &rep.sout)
		rep.drain(ctx, out)
	})
	l.tick(10_000_000)
	if l.c.table.Epoch != epoch {
		t.Fatalf("a table was published after the rebuild: epoch %d -> %d", epoch, l.c.table.Epoch)
	}
	if st := l.c.reps[l.n].Store(); !st.Serving() {
		t.Fatal("the rebuilt store is not serving")
	}
	if err := l.c.leftGated(); err != nil {
		t.Fatal(err)
	}
}

// A table that names the left member in no interval of the PG, arriving while a write of Z's chunk has records in
// flight there, leaves Z gated: the replica drops it once those records are durable.
func TestALeftMemberDropsItsGatedWritesOnceTheirChunkIsResolved(t *testing.T) {
	t.Parallel()
	l := newLeftRun(t, 1, noPlant)
	l.isolated[l.leaving] = true
	l.tick(10_000_000)
	if _, e := l.c.table.entry(pg0); e.Names(l.leaving) {
		t.Fatalf("the table still names the left disk: %+v", e)
	}
	tbl := l.c.table
	l.c.call(l.n, func(ctx *core.Context, rep *Replica, out *ReplicaOutput) {
		buf, err := ctx.Pool.Alloc(core.ChunkSize)
		if err != nil {
			t.Fatal(err)
		}
		copy(ctx.Pool.Bytes(buf), bytes.Repeat([]byte{0x44}, core.ChunkSize))
		rep.st.Write(ctx, Request{Pool: testPool, ID: 1 << 40, Chunk: l.ch, Len: core.ChunkSize, Buf: buf, Version: MakeVersion(intervalOf(l.z)+1, 1)}, &rep.sout)
		rep.SetTable(ctx, tbl, out)
		if !unresolved(rep.st, PoolChunk{testPool, l.ch}) || !slices.Contains(chunksOf(rep.st.Unsettled(nil)), l.ch) {
			t.Fatalf("Z's chunk resolved before the table: %v gated", chunksOf(rep.st.Unsettled(nil)))
		}
	})
	delete(l.isolated, l.leaving)
	l.c.runFor(1_000_000)
	if err := l.c.leftGated(); err != nil {
		t.Fatal(err)
	}
	if st, at, _ := l.gated(); at != 0 {
		t.Fatalf("the left member keeps Z gated: %v", chunksOf(st.Unsettled(nil)))
	}
}

// settleLeftEarlyTrace is neg-settle-left-early's trace over the scheduler of seed: W is acknowledged on disks 2 and 3
// in interval 1, which activates; disk 3 crashes, interval 2 replaces it with disk 1, and disk 3 restarts on that table,
// its replay gating W. Interval 2's peering reaches disk 3 through interval 1, the last activated, before disk 1, whose
// messages to disk 2 are held up. With set's plant, disk 3 has dropped W by then, and its reply without W vetoes W,
// which only disk 2 holds of the up members.
func settleLeftEarlyTrace(t *testing.T, seed uint64, set func(p *replicaPlants)) error {
	c := newRClusterOn(t, pg2Table(), sim.New(seed, sim.DefaultSettings()))
	set(&c.replicaPlants)
	for _, r := range c.reps {
		r.plant = c.replicaPlants
	}
	c.planted = true
	ch := chunkIn(pg0, 1, 0)
	w := c.incWrite(map[core.RequestID]incWrite{}, ch, 1, 1)
	c.until(w)
	c.inv.Register(invAckedKept, c.keepsAcked(ch, w))
	c.settle()
	c.s.CrashRandom(2)
	c.s.Restart(2)
	c.runFor(10_000_000)
	next := c.next(members(Member{Disk: 2}, Member{Disk: 1}))
	if _, e := next.entry(pg0); e.Activated != 1 {
		t.Fatalf("seed %d: interval 1 is not the last activated: %+v", seed, e)
	}
	c.s.Queue(0, 1, 1_000_000)
	c.hand(next, 0, 1, 2)
	c.untilActive()
	c.s.Queue(0, 1, 0)
	c.settle()
	if c.found == nil {
		if rp := c.reply(w); rp.Status != StatusOK {
			t.Fatalf("seed %d: W answered %+v", seed, rp)
		}
	}
	return c.found
}

// A left member that drops its gated writes once the current interval leaves it out loses an acknowledged write on
// settleLeftEarlyTrace, which the correct rule keeps.
func TestALeftMemberSettledEarlyLosesAnAcknowledgedWrite(t *testing.T) {
	t.Parallel()
	seeds.Run(t, 0, 20, func(seed uint64) {
		if err := settleLeftEarlyTrace(t, seed, noPlant); err != nil {
			t.Fatalf("seed %d unplanted: %v", seed, err)
		}
		err := settleLeftEarlyTrace(t, seed, func(p *replicaPlants) { p.settleLeftEarly = true })
		if v, ok := err.(*sim.Violation); !ok || v.Name != invAckedKept {
			t.Fatalf("seed %d planted: %v", seed, err)
		}
	})
}

// The cluster's half of the review case: once the left member has dropped Z, a later move puts its disk back into the
// PG, and the writes it takes there roll Z's segment, the slot lane's open one, closed; checkpoints, due every 16 MiB
// here, pass it, and the cleaner frees it.
func TestALeftMembersDroppedWriteSegmentIsCleanedOnceItTakesWrites(t *testing.T) {
	t.Parallel()
	l := newLeftRunWith(t, 1, noPlant, func(c *Config) { c.Log.MaxReplayBytes = 16 << 20 })
	_, at, seg := l.gated()
	l.tick(10_000_000)
	st := l.c.reps[l.n].Store()
	if got := chunksOf(st.Unsettled(nil)); len(got) != 0 || at == 0 {
		t.Fatalf("the left member keeps %v gated, Z at LSN %d", got, at)
	}
	ms := l.members()
	delete(l.a.drain, l.leaving)
	l.a.drain[ms[0].Disk] = true
	l.publish()
	for i := 0; ; i++ {
		if u, _ := st.Log().Usage(seg); u.State == disklog.SegmentFree {
			break
		}
		if i == 2000 {
			t.Fatalf("segment %d of dropped Z's record is not freed after %d writes", seg, i)
		}
		id := l.c.write(pg0, chunkIn(pg0, 1, uint32(i%8)), 0, bytes.Repeat([]byte{byte(i + 1)}, core.ChunkSize))
		if _, ok := l.answered(id, 30_000_000); !ok {
			t.Fatalf("write %d never answered", i)
		}
	}
	if _, e := l.c.table.entry(pg0); !e.Names(l.leaving) || st.replayPoint() < at {
		t.Fatalf("members %+v, replay point %d short of Z at LSN %d", e.Members, st.replayPoint(), at)
	}
}

// Node seed 13's schedule (#117) on one store: a store hosting a shard on the round driver holds a gated write of a PG it
// has left, which keeps its replay point short while other writes fill its log. Out of room it keeps serving, failing the
// writes that wait, so the left PG's drop still runs and moves the replay point past the write.
func TestAStoreHostingAShardDropsALeftPGsGatedWriteAfterItsLogFills(t *testing.T) {
	t.Parallel()
	cfg := cleanConfig()
	cfg.Log.Reserve, cfg.CleanFree = 4, -1
	h := newHarnessOn(t, cfg, cleanGeo)
	h.s.AddRemote(9, 1, 0, disklog.Replica{})
	z := chunk(1 << 20)
	h.sync(h.persist(0, 1, 2, nil))
	h.gated(z, 0, fill(4*core.BlockSize, 0x7e), 2)
	h.settle()
	var ids []uint64
	for i := 0; !slices.ContainsFunc(ids, func(id uint64) bool { return errors.Is(h.replies[id].Err, disklog.ErrNoSpace) }); i++ {
		if i == 5000 || h.s.Err() != nil {
			t.Fatalf("no write failed for room after %d steps, store error %v", i, h.s.Err())
		}
		if !h.step() {
			ids = append(ids, h.write(chunk(uint32(i)), 0, fill(16*core.BlockSize, byte(i)), 0))
		}
	}
	h.settle()
	at, _ := heldRecord(h.s)
	if !h.s.Serving() || at == 0 || h.s.replayPoint() >= at {
		t.Fatalf("out of room: serving %v (%v), replay point %d, gated write at LSN %d", h.s.Serving(), h.s.Err(), h.s.replayPoint(), at)
	}
	h.settleChunk(z, 0)
	if h.s.replayPoint() < at {
		t.Fatalf("replay point %d short of the dropped write at LSN %d", h.s.replayPoint(), at)
	}
}
