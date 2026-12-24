package chunkstore

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A held write whose header rotted is marked unreadable; a restart while it is still undecided
// must keep every acknowledged write logged after it and still hold the gated write or, its
// record lost and so its chunk unknown, answer its PG's peering as lost.
func TestARestartWithAHeldWritesHeaderRottenKeepsEveryAcknowledgedWrite(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name         string
		header, fail bool
	}{{"header damaged", true, false}, {"header unreadable", true, true}, {"blocks unreadable", false, true}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			x := newHeldRun(t)
			at := x.dataLBA()
			if c.header {
				at = x.it.lba
			}
			if c.fail {
				x.h.disk.Inject(sim.Fault{Effect: sim.FailIO, When: func(op sim.DiskOp, _ *core.Rand) bool {
					return covers(op, at)
				}})
			} else {
				disklogtest.RotHeader(x.h.disk, at, 100, 1)
			}
			x.writes(t, 3*int(x.cfg.Log.MaxReplayBytes)/(4*core.BlockSize))
			if f := x.h.s.ReplayFloor(); !f.Unreadable {
				t.Fatalf("floor %+v not marked unreadable", f)
			}
			x.h.inv.Off(invReplay)
			x.h.crashIf = nil
			x.h.disk.Crash(func(int, core.LBA) bool { return false })
			if !x.h.reopen(disklog.ModeOpen) {
				t.Fatalf("the store does not serve after the restart: %v", x.h.s.Err())
			}
			x.checkAcked(t)
			if g := x.h.s.Gated(testPool, 1); g[0] != 1 && !x.h.s.LostPG(testPool, 0, 1) {
				t.Fatalf("after the restart PG 0 holds %v gated writes and is not lost", g)
			}
		})
	}
}

// A member's record of an acknowledged write, with acknowledged records after it, has its header
// rot or fail every read that spans it before a restart. The member's store opens, the primary
// keeps the write, every acknowledged write reads back, and the member is refilled with it.
func TestARottenHeaderMidLogLosesNoAcknowledgedWrite(t *testing.T) {
	t.Parallel()
	for _, effect := range []sim.FaultEffect{sim.DamageRead, sim.FailIO} {
		t.Run(fmt.Sprint(effect), func(t *testing.T) {
			t.Parallel()
			geo, err := disklog.GeometryFor(diskBytes)
			if err != nil {
				t.Fatal(err)
			}
			r := seededSoleRunOn(t, 1, 2, 3, sim.DefaultSettings(), geo, nil)
			c := r.c
			a, b := chunkIn(pg0, 1, 0), chunkIn(pg0, 1, 1)
			c.until(c.write(pg0, a, 0, bytes.Repeat([]byte{0xaa}, core.BlockSize)))
			c.until(c.write(pg0, b, 0, bytes.Repeat([]byte{0xbb}, core.BlockSize)))
			c.settle()
			ms := r.members()
			p, s := c.node(ms[0].Disk), c.node(ms[1].Disk)
			for _, w := range []struct {
				ch core.ChunkID
				v  byte
			}{{a, 0xcc}, {b, 0xdd}} {
				if rp, ok := r.answered(c.write(pg0, w.ch, 0, bytes.Repeat([]byte{w.v}, core.BlockSize)), 10_000_000); !ok || rp.Status != StatusOK {
					t.Fatalf("write %x answered %+v %v", w.v, rp, ok)
				}
			}
			c.settle()
			va := c.newest(p, a)
			e, ok := c.reps[s].Store().Index().Lookup(testPool, a, 0)
			if !ok || e.Header == 0 {
				t.Fatal("the member maps no block 0 of a")
			}
			loseHeader(c.s.Node(uint32(s)).Disk(0), e.Header, effect)
			c.s.Crash(uint32(s), func(int, int, core.LBA) bool { return false })
			c.s.Restart(uint32(s))
			r.tick(30_000_000)
			if st := c.reps[s].Store(); st == nil || st.Err() != nil {
				t.Fatalf("the member's store does not serve after the restart: %v", st.Err())
			}
			view := c.reps[s].Store().CleanerView(nil)
			seg := uint32(uint64(e.Header) / uint64(geo.SegmentBlocks))
			if i := slices.IndexFunc(view, func(v SegmentView) bool { return v.Segment == seg }); i < 0 || view[i].Why != whyHeld {
				t.Fatalf("the cleaner view of the lost record's segment %d: %+v", seg, view)
			}
			if got := c.newest(p, a); got < va {
				t.Fatalf("the primary rolled acknowledged %d back to %d", va, got)
			}
			for _, w := range []struct {
				ch core.ChunkID
				v  byte
			}{{a, 0xcc}, {b, 0xdd}} {
				if rp, data := r.read(w.ch); rp.Status != StatusOK || data[0] != w.v {
					t.Fatalf("acknowledged %x reads as % x... (status %d)", w.v, data[:min(4, len(data))], rp.Status)
				}
			}
			c.blockIs(s, a, 0, 0xcc)
		})
	}
}

// The primary's record of acknowledged v2, its log's last, has a bit of its header's magic, log ID, sequence or LSN rot
// before a restart (#315, #353): its first sector, with that field set back, still checks, so the replay passes the record as
// lost rather than drop it as a torn round's, and the primary answers peering lost while the other member holds v2
// whole. Peering keeps v2 and refills the primary.
func TestARottenHeaderOnTheLastRecordLosesNoAcknowledgedWrite(t *testing.T) {
	t.Parallel()
	for _, at := range []int{0, 16, 24, 33} {
		t.Run(fmt.Sprint(at), func(t *testing.T) {
			t.Parallel()
			geo, err := disklog.GeometryFor(diskBytes)
			if err != nil {
				t.Fatal(err)
			}
			r := seededSoleRunOn(t, 1, 2, 3, sim.DefaultSettings(), geo, nil)
			c := r.c
			a := chunkIn(pg0, 1, 0)
			c.until(c.write(pg0, a, 0, bytes.Repeat([]byte{0xaa}, core.BlockSize)))
			c.settle()
			p := c.node(r.members()[0].Disk)
			if rp, ok := r.answered(c.write(pg0, a, 0, bytes.Repeat([]byte{0xcc}, core.BlockSize)), 10_000_000); !ok || rp.Status != StatusOK {
				t.Fatalf("v2 answered %+v %v", rp, ok)
			}
			e, ok := c.reps[p].Store().Index().Lookup(testPool, a, 0)
			if !ok || e.Header == 0 {
				t.Fatal("the primary maps no block 0 of a")
			}
			disklogtest.RotHeader(c.s.Node(uint32(p)).Disk(0), e.Header, at, 0x10)
			c.s.Crash(uint32(p), func(int, int, core.LBA) bool { return false })
			c.s.Restart(uint32(p))
			r.tick(60_000_000)
			if rp, data := r.read(a); rp.Status != StatusOK || data[0] != 0xcc {
				t.Fatalf("acknowledged v2 reads as % x... (status %d)", data[:min(4, len(data))], rp.Status)
			}
			c.blockIs(p, a, 0, 0xcc)
		})
	}
}

// A member whose record of acknowledged v2 is lost restarts while the primary, v2's other copy, is
// down: its reply is lost, so peering waits for the primary rather than keep v1.
func TestALostRecordWaitsForItsDownHolder(t *testing.T) {
	t.Parallel()
	if err := lostHolderDown(t, replicaPlants{}); err != nil {
		t.Fatal(err)
	}
}

// With lostCounts, peering takes the lost member's v1 as evidence and drops acknowledged v2.
func TestLostCountsDropsAWriteItsDownHolderHolds(t *testing.T) {
	t.Parallel()
	if err := lostHolderDown(t, replicaPlants{lostCounts: true}); err == nil {
		t.Fatal("the planted bug kept acknowledged v2")
	}
}

// lostHolderDown loses the secondary's record of acknowledged v2 of a, a later write to b vouching
// for its LSN, restarts it while the primary is down, then brings the primary back, and reports a
// read of a that answers other than v2 once it may.
func lostHolderDown(t *testing.T, plants replicaPlants) error {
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
	a, b := chunkIn(pg0, 1, 0), chunkIn(pg0, 1, 1)
	c.until(c.write(pg0, a, 0, bytes.Repeat([]byte{0xaa}, core.BlockSize)))
	c.settle()
	ms := r.members()
	p, s := ms[0].Disk, ms[1].Disk
	ns, np := uint32(c.node(s)), uint32(c.node(p))
	for _, w := range []struct {
		ch core.ChunkID
		v  byte
	}{{a, 0xcc}, {b, 0xdd}} {
		if rp, ok := r.answered(c.write(pg0, w.ch, 0, bytes.Repeat([]byte{w.v}, core.BlockSize)), 10_000_000); !ok || rp.Status != StatusOK {
			t.Fatalf("write %x answered %+v %v", w.v, rp, ok)
		}
	}
	c.settle()
	e, ok := c.reps[ns].Store().Index().Lookup(testPool, a, 0)
	if !ok || e.Header == 0 {
		t.Fatal("the member maps no block 0 of a")
	}
	disklogtest.RotHeader(c.s.Node(ns).Disk(0), e.Header, 60, 1)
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
	if !c.reps[ns].Store().LostPG(testPool, 0, 1) && plants == (replicaPlants{}) {
		t.Fatal("the member decided PG 0 with its other holder down")
	}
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

// A recovery write's block lands in one record
// and the entry that ends it, which maps the chunk whole at the recovered version, in the next.
// The first record is lost and the second durable: replay maps the chunk whole at the recovered
// version over its old blocks. The store, answering lost, must still not report the chunk whole
// and unlisted at that version, or the primary leaves it off the missing list, counts it as a
// source and never refills it, and the member serves the old bytes as the kept version.
func TestALostRecordUnderARecoveredEntryLeavesTheChunkInDoubt(t *testing.T) {
	t.Parallel()
	for _, effect := range []sim.FaultEffect{sim.DamageRead, sim.FailIO} {
		t.Run(fmt.Sprint(effect), func(t *testing.T) {
			t.Parallel()
			h := newRecoveryHarness(t)
			c := core.ChunkID{Volume: 1, Inode: 7, Index: 9}
			other := core.ChunkID{Volume: 1, Inode: 7, Index: 10}
			kept := MakeVersion(3, 1)
			h.sync(h.memberWrite(c, 0, 4, kept, 1))
			h.sync(h.memberWrite(c, 2, 2, MakeVersion(3, 2), 9))
			h.changed = true
			h.sync(h.persist(0, 1, 4, []ChunkVersion{{Chunk: c, Version: kept}}))
			h.sync(h.recoverWrite(Request{Pool: testPool, Chunk: c, HasVer: true, Ver: kept, Interval: 4, Buf: recoveryBuf(h, map[uint16]byte{0: 0x77})}))
			h.sync(h.memberWrite(other, 0, 1, MakeVersion(4, 1), 3))
			h.sync(h.memberWrite(other, 1, 1, MakeVersion(4, 2), 4))
			x, ok := h.s.Index().Lookup(testPool, c, 0)
			if !ok || x.Header == 0 {
				t.Fatal("no mapping of the recovery's block")
			}
			var recLSN, writeLSN uint64
			for _, r := range h.records {
				for _, e := range r.entries {
					if e.Chunk == c && e.Version == kept && e.Kind == disklog.EntryRecovered {
						recLSN = r.lsn
					}
					if e.Chunk == c && e.Version == kept && e.Kind == disklog.EntryWrite && e.First == 0 && e.Count == 1 {
						writeLSN = r.lsn
					}
				}
			}
			if recLSN <= writeLSN {
				t.Fatalf("the recovered entry (LSN %d) is not after its write's record (LSN %d)", recLSN, writeLSN)
			}
			loseHeader(h.disk, x.Header, effect)
			h.inv.Off(invReplay)
			h.inv.Off(invReads)
			h.inv.Off(invAcked)
			restart(h)
			if h.s.Err() != nil {
				t.Fatalf("the store does not open: %v", h.s.Err())
			}
			if h.s.LostLSN() != writeLSN || !h.s.LostPG(testPool, 0, 1) {
				t.Fatalf("lost LSN %d (want %d), PG lost %v", h.s.LostLSN(), writeLSN, h.s.LostPG(testPool, 0, 1))
			}
			got, _ := h.peerState(0, 1)
			for _, p := range got {
				if p.Chunk == c && p.Whole == kept && !p.Listed {
					b := h.readNow(c, 0, core.BlockSize)
					t.Fatalf("the lost store reports %+v: whole at the recovered version and unlisted, while block 0 reads %#x, not the recovered 0x77", p, b[0])
				}
			}
		})
	}
}

// A decision marker logged after a lost record, replayed, does not end its PG's lostness: the lost
// record may hold what that decision left the member off the list for. Only a decision persisted
// after the restart does. lostReplayClears lets the replayed marker end it.
func TestADecisionReplayedPastALostRecordLeavesItsPGLost(t *testing.T) {
	if lost := replayedDecisionLost(t, plants{}); !lost {
		t.Fatal("a decision replayed past the lost record ended PG 0's lostness")
	}
}

func TestLostReplayClearsEndsLostnessOnReplay(t *testing.T) {
	if lost := replayedDecisionLost(t, plants{lostReplayClears: true}); lost {
		t.Fatal("with lostReplayClears, PG 0 is still lost")
	}
}

func replayedDecisionLost(t *testing.T, p plants) bool {
	h := newRecoveryHarness(t)
	h.plant = p
	c := core.ChunkID{Volume: 1, Inode: 7, Index: 9}
	h.sync(h.memberWrite(c, 0, 1, MakeVersion(3, 1), 1))
	x, ok := h.s.Index().Lookup(testPool, c, 0)
	if !ok || x.Header == 0 {
		t.Fatal("no mapping of the write's block")
	}
	h.changed = true
	h.sync(h.persist(0, 1, 4, nil))
	h.sync(h.memberWrite(c, 0, 1, MakeVersion(4, 1), 2))
	disklogtest.RotHeader(h.disk, x.Header, 60, 1)
	h.inv.Off(invReplay)
	h.inv.Off(invReads)
	h.inv.Off(invAcked)
	restart(h)
	if h.s.Err() != nil || h.s.LostLSN() == 0 {
		t.Fatalf("the store opens with %v, lost LSN %d; want open past a lost record", h.s.Err(), h.s.LostLSN())
	}
	return h.s.LostPG(testPool, 0, 1)
}

// lostUnderB writes chunk a at 3.1, then chunk b's block 0 at 3.1 and block 1 at 3.2, and restarts the store with the
// record of b's 3.1 lost.
func lostUnderB(t *testing.T) (h *harness, a, b core.ChunkID) {
	h = newRecoveryHarness(t)
	a, b = core.ChunkID{Volume: 1, Inode: 7, Index: 1}, core.ChunkID{Volume: 1, Inode: 7, Index: 2}
	h.sync(h.memberWrite(a, 0, 1, MakeVersion(3, 1), 1))
	h.sync(h.memberWrite(b, 0, 1, MakeVersion(3, 1), 2))
	x, ok := h.s.Index().Lookup(testPool, b, 0)
	if !ok || x.Header == 0 {
		t.Fatal("no mapping of b's block")
	}
	h.sync(h.memberWrite(b, 1, 1, MakeVersion(3, 2), 3))
	disklogtest.RotHeader(h.disk, x.Header, 60, 1)
	h.inv.Off(invReplay)
	h.inv.Off(invReads)
	h.inv.Off(invAcked)
	restart(h)
	if h.s.Err() != nil || h.s.LostLSN() == 0 {
		t.Fatalf("the store opens with %v, lost LSN %d; want open past a lost record", h.s.Err(), h.s.LostLSN())
	}
	return h, a, b
}

// A chunk named only before the lost record keeps its whole version in the lost store's report:
// what replay applied before the record cannot rest on it.
func TestAChunkWrittenBeforeALostRecordStaysWhole(t *testing.T) {
	h, a, b := lostUnderB(t)
	got, _ := h.peerState(0, 1)
	for _, p := range got {
		if p.Chunk == a && (p.Whole != MakeVersion(3, 1) || p.Doubt != 0) {
			t.Fatalf("a, written before the lost record, reports %+v", p)
		}
		if p.Chunk == b && p.Whole != 0 {
			t.Fatalf("b, written after the lost record, reports %+v; want whole at no version", p)
		}
	}
}

// A chunk the lost store answers in doubt and whole at no version is the image of nothing: claimed as the image of 3.2,
// its block 0 gone with the lost record, a decision keeping 3.2 would leave the disk off the list and take it as a source.
func TestAChunkInDoubtPastALostRecordIsNoImage(t *testing.T) {
	h, _, b := lostUnderB(t)
	got, _ := h.peerState(0, 1)
	if i := slices.IndexFunc(got, func(p ChunkPeer) bool { return p.Chunk == b }); i < 0 || got[i].Whole != 0 {
		t.Fatalf("b reports %v; the shape needs it whole at no version", got)
	}
	if im := h.s.Images(testPool, 0, 1, got, nil); slices.ContainsFunc(im, func(cv ChunkVersion) bool { return cv.Chunk == b }) {
		t.Fatalf("b, its block 0 lost, is reported the image of %v", im)
	}
}

// A lost store whose index fails a run check rebuilds it from the log. Until it serves again it answers nothing from the
// index it is rebuilding: a replay not yet past the lost record's mark holds b whole at 3.2, which acknowledged a member's
// resend of 3.2 though b's block 0 at 3.1 is lost, and before the manifest loads there is no index to read.
func TestALostStoreRebuildingItsIndexClaimsNothingWhole(t *testing.T) {
	h, _, b := lostUnderB(t)
	h.startRebuild()
	for steps := 0; h.step() || !h.s.Serving(); steps++ {
		if steps == 100_000 {
			t.Fatalf("no serving after %d steps: %v", steps, h.s.Err())
		}
		if h.s.Serving() {
			continue
		}
		if w := h.s.Whole(testPool, b); w != 0 {
			t.Fatalf("rebuilding, b is answered whole at %#x", w)
		}
		if h.s.LostPG(testPool, 0, 1) {
			t.Fatal("rebuilding, PG 0 is answered lost from the index being rebuilt")
		}
	}
	if w := h.s.Whole(testPool, b); w != 0 || !h.s.LostPG(testPool, 0, 1) {
		t.Fatalf("rebuilt, b is whole at %#x and PG 0 lost %v; want 0 and lost", w, h.s.LostPG(testPool, 0, 1))
	}
}

// A store hosting a Raft shard fails to open past a lost record, as on a corrupt log, at every
// restart: the record may hold a Raft entry or vote its replica acknowledged, so the replica never
// starts again under its ID to vote on a log short of it. The record is mid-log or the last.
func TestAStoreHostingRaftFailsOpenPastALostRecord(t *testing.T) {
	for _, lost := range []uint32{1, 2} {
		r := newRaftRig(t, raftConfig(), raftGeometry, 7)
		rep := disklog.Replica{Group: 10, ID: 2}
		r.s.AddRemote(9, 2, 4, rep)
		for i := range uint32(3) {
			r.chunkWrite(chunk(i), fill(core.BlockSize, byte(i+1)))
			r.settle()
		}
		x, ok := r.s.Index().Lookup(testPool, chunk(lost), 0)
		if !ok || x.Header == 0 {
			t.Fatalf("no mapping of chunk %d's block", lost)
		}
		disklogtest.RotHeader(r.disk, x.Header, 60, 1)
		r.failsOpenAtTwoRestarts(t, func() { r.s.AddRemote(9, 2, 4, rep) })
	}
}

// A store hosting a shard whose record of one of the shard's rounds is lost mid-log, rounds and
// chunk writes after it, fails to open at two restarts in a row.
func TestAStoreHostingRaftFailsOpenPastALostRoundRecord(t *testing.T) {
	failsOpenPastALostRoundRecord(t, false)
}

// A lost round record whose header checks names the round, but a hosted shard cannot halt: the
// store still fails to open as on a corrupt log.
func TestAStoreHostingRaftFailsOpenPastALostRoundRecordWithACheckedHeader(t *testing.T) {
	failsOpenPastALostRoundRecord(t, true)
}

// failsOpenPastALostRoundRecord flips a bit in the header of a record mid-log holding a round of a
// hosted shard, or in its blob block when blob is set, and checks the store fails to open.
func failsOpenPastALostRoundRecord(t *testing.T, blob bool) {
	r := newRaftRig(t, raftConfig(), raftGeometry, 7)
	k := r.shards[0]
	for i := range uint32(12) {
		r.write(k, 2, 300)
		r.settle()
		r.chunkWrite(chunk(i), fill(core.BlockSize, byte(i+1)))
		r.settle()
	}
	var rounds []core.LBA
	for lba := core.LBA(0); uint64(lba) < r.disk.Blocks(); lba++ {
		b := r.disk.Durable(lba)
		if b == nil || string(b[:4]) != "RSRC" {
			continue
		}
		at := disklog.Place{Offset: binary.LittleEndian.Uint32(b[12:]), LogID: binary.LittleEndian.Uint64(b[16:]), Seq: binary.LittleEndian.Uint64(b[24:])}
		left := uint32(raftGeometry.SegmentBlocks) - uint32(uint64(lba)%uint64(raftGeometry.SegmentBlocks))
		h, err := disklog.DecodeHeader(r.disk.Read(lba, 16), at, left, nil)
		if err == nil && slices.ContainsFunc(h.Entries, func(e disklog.Entry) bool { return e.IsRaft() && e.Owner == 7 }) {
			flip := lba
			if blob {
				flip += core.LBA(h.Layout.HeaderBlocks)
			}
			rounds = append(rounds, flip)
		}
	}
	if len(rounds) < 6 {
		t.Fatalf("%d round records", len(rounds))
	}
	disklogtest.RotHeader(r.disk, rounds[len(rounds)/2], 60, 1)
	r.failsOpenAtTwoRestarts(t, func() {
		n := newKVShard(t, 7, r.maxPiece)
		r.s.AddRaft(7, n.st, n)
	})
}

// failsOpenAtTwoRestarts restarts the store twice, host adding its shards before replay, and
// fails unless each open fails as on a corrupt log and leaves the disk as it was, so that a start that reads the record
// well still opens it.
func (r *raftRig) failsOpenAtTwoRestarts(t *testing.T, host func()) {
	t.Helper()
	wrote := r.wrote
	for restart := range 2 {
		r.s.Close()
		r.queue, r.timerAt, r.out, r.held = nil, 0, Output{}, nil
		r.pool = sim.NewPool(32<<20, 0)
		r.ctx.Pool = r.pool
		var err error
		if r.s, err = Open(&r.ctx, r.cfg, r.disk.Blocks(), &r.out); err == nil {
			host()
			r.take()
			for n := 0; n < settleSteps && r.step(); n++ {
			}
			err = r.s.Err()
		}
		var corrupt *disklog.CorruptError
		if !errors.As(err, &corrupt) {
			t.Fatalf("restart %d: the store hosting a shard opened past a lost record: %v", restart, err)
		}
		if r.wrote != wrote {
			t.Fatalf("restart %d: a store that refused its log wrote %d bytes", restart, r.wrote-wrote)
		}
	}
}

// A checkpoint past the lost record, then a second restart before PG 0 decides: replay no longer
// passes the record, and the store must still report b, written after it, whole at no version.
func TestALostRecordsChunksStayInDoubtPastACheckpoint(t *testing.T) {
	h := newRecoveryHarness(t)
	a, b := core.ChunkID{Volume: 1, Inode: 7, Index: 1}, core.ChunkID{Volume: 1, Inode: 7, Index: 2}
	h.sync(h.memberWrite(a, 0, 1, MakeVersion(3, 1), 1))
	h.sync(h.memberWrite(b, 0, 1, MakeVersion(3, 1), 2))
	x, ok := h.s.Index().Lookup(testPool, b, 0)
	if !ok || x.Header == 0 {
		t.Fatal("no mapping of b's block")
	}
	h.sync(h.memberWrite(b, 1, 1, MakeVersion(3, 2), 3))
	disklogtest.RotHeader(h.disk, x.Header, 60, 1)
	h.inv.Off(invReplay)
	h.inv.Off(invReads)
	h.inv.Off(invAcked)
	restart(h)
	lost := h.s.LostLSN()
	if h.s.Err() != nil || lost == 0 {
		t.Fatalf("the store opens with %v, lost LSN %d; want open past a lost record", h.s.Err(), lost)
	}
	for i := uint32(1); h.s.Log().ReplayFloor() <= lost; i++ {
		if i == 500 {
			t.Fatalf("replay floor %d, not past the lost record %d after %d writes", h.s.Log().ReplayFloor(), lost, i)
		}
		h.sync(h.memberWrite(a, uint16(i%8), 1, MakeVersion(4, i), byte(i)))
	}
	restart(h)
	if h.s.Err() != nil || h.s.LostLSN() != 0 {
		t.Fatalf("the second open: %v, lost LSN %d; want a replay past the checkpoint alone", h.s.Err(), h.s.LostLSN())
	}
	if !h.s.LostPG(testPool, 0, 1) {
		t.Fatal("PG 0 is no longer lost after the second restart")
	}
	got, _ := h.peerState(0, 1)
	for _, p := range got {
		if p.Chunk == b && p.Whole != 0 {
			t.Fatalf("b, written after the lost record, reports %+v after the second restart; want whole at no version", p)
		}
	}
}

// A replay past a lost record answers every PG lost until its next decision, as the epoch model's
// lost[d] = PG does across restarts. PG 1's only write sat in the lost record, so no entry after it
// names a chunk of PG 1: once a checkpoint passes the record, the second restart still answers PG 1
// lost. A restart past another lost record makes it lost again after its decision, and a decision of
// the PG it split from ends that.
func TestAPGWrittenOnlyInALostRecordStaysLostPastACheckpoint(t *testing.T) {
	h := newRecoveryHarness(t)
	pg1 := core.PGID{Pool: testPool, Index: 1}
	a, c := chunkIn(pg0, 2, 0), chunkIn(pg1, 2, 0)
	h.sync(h.memberWrite(a, 0, 1, MakeVersion(3, 1), 1))
	h.sync(h.memberWrite(c, 0, 1, MakeVersion(3, 1), 2))
	x, ok := h.s.Index().Lookup(testPool, c, 0)
	if !ok || x.Header == 0 {
		t.Fatal("no mapping of c's block")
	}
	h.sync(h.memberWrite(a, 1, 1, MakeVersion(3, 2), 3))
	lost := restartPastALostRecord(t, h, x.Header)
	passLostRecord(t, h, lost, a, 4)
	if !h.s.LostPG(testPool, 1, 2) {
		t.Fatal("PG 1, whose only write the lost record held, is no longer lost after a checkpoint and a second restart")
	}
	h.changed = true
	h.sync(h.persist(1, 2, 5, nil))
	if h.s.LostPG(testPool, 1, 2) || !h.s.LostPG(testPool, 0, 2) {
		t.Fatalf("after PG 1's decision: PG 0 lost %v, PG 1 lost %v; want only PG 0", h.s.LostPG(testPool, 0, 2), h.s.LostPG(testPool, 1, 2))
	}
	h.sync(h.memberWrite(a, 2, 1, MakeVersion(6, 1), 6))
	x, ok = h.s.Index().Lookup(testPool, a, 2)
	if !ok || x.Header == 0 {
		t.Fatal("no mapping of a's block 2")
	}
	h.sync(h.memberWrite(a, 3, 1, MakeVersion(6, 2), 7))
	restartPastALostRecord(t, h, x.Header)
	if !h.s.LostPG(testPool, 1, 2) {
		t.Fatal("a restart past a second lost record leaves PG 1 not lost, by its decision after the first")
	}
	h.sync(h.persist(0, 1, 7, nil))
	if h.s.LostPG(testPool, 1, 2) {
		t.Fatal("PG 1 is still lost after a decision of the PG it split from")
	}
}

// A decision logged after the lost record but before the restart that found it, replayed again by
// a later restart whose replay starts between the two (a write held for its PG's
// decision keeps the floor there), does not
// end its PG's lostness: only a decision logged since that restart does, replayed too.
func TestADecisionLoggedBeforeTheLossLeavesItsPGLostOnALaterReplay(t *testing.T) {
	h := newRecoveryHarness(t)
	pg1 := core.PGID{Pool: testPool, Index: 1}
	a, w := chunkIn(pg0, 2, 0), chunkIn(pg1, 2, 0)
	h.changed = true
	h.sync(h.persist(1, 2, 2, nil))
	h.sync(h.memberWrite(a, 0, 1, MakeVersion(3, 1), 1))
	x, ok := h.s.Index().Lookup(testPool, a, 0)
	if !ok || x.Header == 0 {
		t.Fatal("no mapping of a's block")
	}
	h.sync(h.memberWrite(a, 1, 1, MakeVersion(3, 2), 2))
	h.sync(h.memberWrite(w, 0, 1, MakeVersion(3, 1), 3))
	h.changed = true
	h.sync(h.persist(0, 2, 4, nil))
	decision := h.records[len(h.records)-1].lsn
	lost := restartPastALostRecord(t, h, x.Header)
	if !h.s.LostPG(testPool, 0, 2) {
		t.Fatal("PG 0 is not lost after the restart past the lost record")
	}
	if floor := passLostRecord(t, h, lost, a, 5); floor > decision {
		t.Fatalf("replay floor %d is past the decision's record %d: the case needs a replay of it", floor, decision)
	}
	if !h.s.LostPG(testPool, 0, 2) {
		t.Fatal("the decision logged before the restart that found the disk lost ended PG 0's lostness on a later replay")
	}
	h.changed = true
	h.sync(h.persist(0, 2, 6, nil))
	if h.s.LostPG(testPool, 0, 2) || !h.s.LostPG(testPool, 1, 2) {
		t.Fatalf("after PG 0's next decision: PG 0 lost %v, PG 1 lost %v; want only PG 1", h.s.LostPG(testPool, 0, 2), h.s.LostPG(testPool, 1, 2))
	}
	restart(h)
	if h.s.LostPG(testPool, 0, 2) || !h.s.LostPG(testPool, 1, 2) {
		t.Fatalf("after a restart that replays PG 0's next decision: PG 0 lost %v, PG 1 lost %v; want only PG 1", h.s.LostPG(testPool, 0, 2), h.s.LostPG(testPool, 1, 2))
	}
}

// restartPastALostRecord rots the header at lba and restarts, returning the lost record's LSN.
func restartPastALostRecord(t *testing.T, h *harness, lba core.LBA) uint64 {
	t.Helper()
	disklogtest.RotHeader(h.disk, lba, 60, 1)
	h.inv.Off(invReplay)
	h.inv.Off(invReads)
	h.inv.Off(invAcked)
	restart(h)
	if h.s.Err() != nil || h.s.LostLSN() == 0 {
		t.Fatalf("the store opens with %v, lost LSN %d; want open past a lost record", h.s.Err(), h.s.LostLSN())
	}
	return h.s.LostLSN()
}

// passLostRecord writes chunk c at interval until the replay floor passes LSN lost, then restarts,
// returning that floor.
func passLostRecord(t *testing.T, h *harness, lost uint64, c core.ChunkID, interval uint32) uint64 {
	t.Helper()
	for i := uint32(1); h.s.Log().ReplayFloor() <= lost; i++ {
		if i == 500 {
			t.Fatalf("replay floor %d, not past the lost record %d after %d writes", h.s.Log().ReplayFloor(), lost, i)
		}
		h.sync(h.memberWrite(c, uint16(i%8), 1, MakeVersion(interval, i), byte(i)))
	}
	floor := h.s.Log().ReplayFloor()
	restart(h)
	if h.s.Err() != nil || h.s.LostLSN() != 0 {
		t.Fatalf("the second open: %v, lost LSN %d; want a replay past the checkpoint alone", h.s.Err(), h.s.LostLSN())
	}
	return floor
}

// record: the next replay passes it again, and the model's RestartState makes every PG lost again.
func TestACrashBeforeTheFirstCheckpointMakesADecidedPGLostAgain(t *testing.T) {
	h := newRecoveryHarness(t)
	pg1 := core.PGID{Pool: testPool, Index: 1}
	a, c := chunkIn(pg0, 2, 0), chunkIn(pg1, 2, 0)
	h.sync(h.memberWrite(a, 0, 1, MakeVersion(3, 1), 1))
	h.sync(h.memberWrite(c, 0, 1, MakeVersion(3, 1), 2))
	x, ok := h.s.Index().Lookup(testPool, c, 0)
	if !ok || x.Header == 0 {
		t.Fatal("no mapping of c's block")
	}
	h.sync(h.memberWrite(a, 1, 1, MakeVersion(3, 2), 3))
	lost := restartPastALostRecord(t, h, x.Header)
	h.changed = true
	h.sync(h.persist(1, 2, 5, nil))
	if h.s.LostPG(testPool, 1, 2) || !h.s.LostPG(testPool, 0, 2) {
		t.Fatalf("after PG 1's decision: PG 0 lost %v, PG 1 lost %v", h.s.LostPG(testPool, 0, 2), h.s.LostPG(testPool, 1, 2))
	}
	if f := h.s.Log().ReplayFloor(); f > lost {
		t.Fatalf("floor %d already past the lost record %d", f, lost)
	}
	restart(h)
	if h.s.Err() != nil || h.s.LostLSN() == 0 {
		t.Fatalf("the second open: %v, lost LSN %d; want the replay to pass the lost record again", h.s.Err(), h.s.LostLSN())
	}
	if !h.s.LostPG(testPool, 1, 2) || !h.s.LostPG(testPool, 0, 2) {
		t.Fatalf("a second lossy restart: PG 0 lost %v, PG 1 lost %v; want both", h.s.LostPG(testPool, 0, 2), h.s.LostPG(testPool, 1, 2))
	}
	if err := h.s.Index().Check(); err != nil {
		t.Fatal(err)
	}
}

// A decision of a split child ends that child's lostness and its own children's, not its
// sibling's nor its parent's, before and after a checkpoint and a restart.
func TestASplitChildsDecisionEndsOnlyItsSubtree(t *testing.T) {
	h := newRecoveryHarness(t)
	pg1 := core.PGID{Pool: testPool, Index: 1}
	a, c := chunkIn(pg0, 2, 0), chunkIn(pg1, 2, 0)
	h.sync(h.memberWrite(a, 0, 1, MakeVersion(3, 1), 1))
	h.sync(h.memberWrite(c, 0, 1, MakeVersion(3, 1), 2))
	x, ok := h.s.Index().Lookup(testPool, c, 0)
	if !ok || x.Header == 0 {
		t.Fatal("no mapping of c's block")
	}
	h.sync(h.memberWrite(a, 1, 1, MakeVersion(3, 2), 3))
	lost := restartPastALostRecord(t, h, x.Header)
	h.changed = true
	h.sync(h.persist(2, 4, 5, nil))
	check := func(when string) {
		t.Helper()
		for _, w := range []struct {
			pg, pgs uint32
			lost    bool
		}{{2, 4, false}, {4, 8, false}, {5, 8, false}, {3, 4, true}, {6, 8, true}, {1, 2, true}, {0, 2, true}, {0, 1, true}} {
			if got := h.s.LostPG(testPool, w.pg, w.pgs); got != w.lost {
				t.Errorf("%s: PG %d of %d lost %v, want %v", when, w.pg, w.pgs, got, w.lost)
			}
		}
	}
	check("live")
	passLostRecord(t, h, lost, a, 6)
	check("past a checkpoint")
	if err := h.s.Index().Check(); err != nil {
		t.Fatal(err)
	}
}

// loseHeader makes the record whose header is at lba lost: its reads fail, or its first sector
// rots (rot past the first sector leaves a header that sector holds whole readable).
func loseHeader(d *sim.Disk, lba core.LBA, effect sim.FaultEffect) {
	if effect == sim.DamageRead {
		disklogtest.RotHeader(d, lba, 60, 1)
		return
	}
	d.StickyBad(lba, lba, effect)
}
