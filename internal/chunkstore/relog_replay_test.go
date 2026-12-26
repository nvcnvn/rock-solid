package chunkstore

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// relogRun is a primary's store in interval 2 of PG 0, whose chunk z takes gated writes while other
// chunks' writes age them past the replay window.
type relogRun struct {
	*harness
	z, hold core.ChunkID
	n       int
	asked   []struct{ request, version uint64 }
}

var relogGeometry = disklog.Geometry{SegmentBlocks: 64, SegmentCount: 96}

// relogConfig is a store's settings at a replay window of the given segments.
func relogConfig(segments uint64) Config {
	cfg := testConfig()
	cfg.Log.MaxReplayBytes = segments * uint64(relogGeometry.SegmentBlocks) * core.BlockSize
	cfg.Log.CompactionStepBytes = core.BlockSize
	cfg.Log.NoReserve, cfg.Log.Reserve = false, cfg.formulaReserve(relogGeometry.SegmentBlocks)
	cfg.CleanFree = 4
	return cfg
}

func newRelogRun(t *testing.T, missing ...ChunkVersion) *relogRun {
	r := &relogRun{harness: newHarnessOn(t, relogConfig(8), relogGeometry), z: chunk(3), hold: chunk(4)}
	r.inv.Off(invReads)
	r.inv.Off(invReplay)
	r.inv.Off(invMove)
	r.sync(r.persist(0, 1, 2, missing))
	return r
}

// other logs four blocks of another chunk.
func (r *relogRun) other() {
	r.n++
	r.write(chunk(1), uint32(r.n%16)*4*core.BlockSize, fill(4*core.BlockSize, byte(r.n)), 0)
}

// put orders a gated write of z whose blocks from first on hold v, sent as the client's request v.
func (r *relogRun) put(first, n uint16, v byte) {
	r.writeReq(r.z, uint32(first)*core.BlockSize, fill(int(n)*core.BlockSize, v),
		Request{Interval: 2, Gated: true, PGs: 1, Session: 1, Incarnation: 1, Request: uint64(v), Oldest: 1})
	r.settle()
	r.asked = append(r.asked, struct{ request, version uint64 }{uint64(v), r.s.Newest(testPool, r.z)})
}

// punch orders a gated punch of n blocks of z from first on, sent as the client's request req.
func (r *relogRun) punch(first, n uint16, req uint64) {
	r.changed = true
	r.s.Punch(&r.ctx, Request{Pool: testPool, ID: r.id(), Chunk: r.z, Off: uint32(first) * core.BlockSize, Len: uint32(n) * core.BlockSize,
		Interval: 2, Gated: true, PGs: 1, Session: 1, Incarnation: 1, Request: req, Oldest: 1}, &r.out)
	r.take()
	r.settle()
}

// refill orders the recovery write of z, kept at version 1.9, whose source holds blocks and, as a source's image says, holes in all others.
func (r *relogRun) refill(blocks map[uint16]byte) {
	var holes []uint16
	for b := range uint16(core.BlocksPerChunk) {
		if _, ok := blocks[b]; !ok {
			holes = append(holes, b)
		}
	}
	r.recoverWrite(Request{Pool: testPool, Chunk: r.z, Interval: 2, Gated: true, Ver: MakeVersion(1, 9), Buf: recoveryBuf(r.harness, blocks, holes...)})
	r.settle()
}

// items is the items of z's gated version v.
func (r *relogRun) items(v uint64) []item {
	for _, oi := range r.s.chunks[r.s.chunkOf[PoolChunk{testPool, r.z}]].pending {
		if o := &r.s.ops[oi]; o.version == v && !o.req.Recover {
			return o.items
		}
	}
	r.t.Fatalf("version %x of z is not pending", v)
	return nil
}

// replayFrom makes the next manifest replay from here: a write of another chunk is logged and left undecided.
func (r *relogRun) replayFrom() {
	r.gated(r.hold, 0, fill(core.BlockSize, 0xee), 2)
	r.settle()
}

// agePastWindow writes other chunks until item k of z's version v has been logged again, and stops at once.
func (r *relogRun) agePastWindow(v uint64, k int) {
	r.t.Helper()
	first := r.items(v)[k].lsn
	for i := 0; r.items(v)[k].lsn == first; i++ {
		if i == 20_000 {
			r.t.Fatalf("item %d of version %x was never logged again", k, v)
		}
		if !r.step() {
			r.other()
		}
	}
}

// half writes other chunks for half a replay window.
func (r *relogRun) half() {
	for range r.cfg.Log.MaxReplayBytes / (8 * core.BlockSize) {
		r.other()
		r.settle()
	}
}

// commitAll commits z's pending versions, as once every member acknowledged them.
func (r *relogRun) commitAll() {
	for len(r.s.Unsettled(nil)) > 0 {
		ci, ok := r.s.chunkOf[PoolChunk{testPool, r.z}]
		if !ok {
			break
		}
		o := &r.s.ops[r.s.chunks[ci].pending[0]]
		r.s.Commit(&r.ctx, testPool, r.z, o.req.ID, &r.out)
		r.take()
		r.settle()
	}
}

// checkpoint writes a manifest and other chunks until it is the one a restart replays from.
func (r *relogRun) checkpoint() {
	r.t.Helper()
	r.s.beginCheckpoint(&r.ctx, true, &r.out)
	r.take()
	r.settle()
	from := r.s.replayLSN
	for i := 0; r.s.Log().ReplayFloor() < from; i++ {
		if i == 1000 {
			r.t.Fatalf("the replay floor %d never reached %d", r.s.Log().ReplayFloor(), from)
		}
		r.other()
		r.settle()
	}
}

// decide persists interval 3's decision, which keeps of each chunk the newest version the disk holds whole.
func (r *relogRun) decide() {
	r.sync(r.persist(0, 1, 3, nil))
	for _, c := range []core.ChunkID{r.z, r.hold} {
		r.settleChunk(c, r.s.Settled(testPool, c))
	}
}

// A gated write waits for its commit long enough that some of its records are logged again, so that they stop
// holding the replay floor, and a checkpoint's manifest replays from past its first records but before the new ones.
// A crash at any later point, and another before peering decides, keep every acknowledged write of the chunk, and the
// disk reports the newest acknowledged version whole.
func TestARestartKeepsTheWritesAfterOneLoggedAgainInPart(t *testing.T) {
	t.Parallel()
	type want struct {
		block uint16
		v     byte
	}
	for _, c := range []struct {
		name string
		list bool
		run  func(r *relogRun)
		want []want
	}{
		{"the writer entry alone, then committed", false, func(r *relogRun) {
			r.put(0, 2, 1)
			r.half()
			r.replayFrom()
			r.agePastWindow(MakeVersion(2, 1), 0)
			r.commitAll()
			r.checkpoint()
			r.put(1, 1, 2)
			r.put(5, 1, 3)
			r.commitAll()
		}, []want{{0, 1}, {1, 2}, {5, 3}}},
		{"the whole write, committed with one that overwrote it", false, func(r *relogRun) {
			r.gated(r.z, 0, fill(2*core.BlockSize, 1), 2)
			r.settle()
			r.half()
			r.put(0, 1, 2)
			r.replayFrom()
			r.agePastWindow(MakeVersion(2, 1), 0)
			r.commitAll()
			r.checkpoint()
		}, []want{{0, 2}, {1, 1}}},
		{"the first records of a write in several, none committed", false, func(r *relogRun) {
			n := r.s.maxWrite + 1
			r.put(0, n, 1)
			r.agePastWindow(MakeVersion(2, 1), 1)
			r.checkpoint()
			r.put(1, 1, 2)
		}, []want{{0, 1}, {1, 2}}},
		{"a write uncommitted below a recovery", true, func(r *relogRun) {
			r.put(0, 1, 1)
			r.half()
			r.put(1, 1, 2)
			r.refill(map[uint16]byte{0: 9, 1: 9, 2: 9})
			r.agePastWindow(MakeVersion(2, 1), 1)
			r.settle()
			r.checkpoint()
		}, []want{{0, 1}, {1, 2}, {2, 9}}},
		{"two writes uncommitted below a recovery", true, func(r *relogRun) {
			r.put(0, 1, 1)
			r.put(1, 1, 2)
			r.put(2, 1, 3)
			r.refill(map[uint16]byte{0: 1, 1: 2, 3: 9})
		}, []want{{0, 1}, {1, 2}, {2, 3}, {3, 9}}},
		{"a write uncommitted below a recovery it covers", true, func(r *relogRun) {
			r.put(0, 1, 1)
			r.half()
			r.refill(map[uint16]byte{0: 9})
			r.agePastWindow(MakeVersion(2, 1), 1)
			r.settle()
			r.checkpoint()
		}, []want{{0, 1}}},
		{"a recovery between two committed writes", true, func(r *relogRun) {
			r.replayFrom()
			r.put(0, 1, 1)
			r.refill(map[uint16]byte{0: 9, 1: 9, 2: 9})
			r.put(1, 1, 2)
			r.commitAll()
			r.checkpoint()
		}, []want{{0, 1}, {1, 2}, {2, 9}}},
		{"a recovery under the version of a committed write", true, func(r *relogRun) {
			r.put(0, 1, 1)
			r.commitAll()
			r.checkpoint()
			r.refill(map[uint16]byte{0: 9, 1: 9})
		}, []want{{0, 1}, {1, 9}}},
	} {
		for _, when := range []string{"decided before the crash", "peering after the crash", "peering after a second crash"} {
			t.Run(c.name+"/"+when, func(t *testing.T) {
				t.Parallel()
				var missing []ChunkVersion
				if c.list {
					missing = []ChunkVersion{{Chunk: chunk(3), Version: MakeVersion(1, 9)}}
				}
				r := newRelogRun(t, missing...)
				if c.list {
					r.s.Cover(testPool, r.z, 2)
				}
				c.run(r)
				newest := r.s.Newest(testPool, r.z)
				decided := when == "decided before the crash"
				if decided {
					r.decide()
				}
				restart(r.harness)
				if when == "peering after a second crash" {
					for range 3 {
						r.half()
					}
					r.checkpoint()
					restart(r.harness)
				}
				if got := r.s.Whole(testPool, r.z); got != newest {
					t.Errorf("after the restart the disk reports version %x whole, want %x", got, newest)
				}
				if !decided {
					r.decide()
				}
				for _, w := range c.want {
					if got := r.readNow(r.z, uint32(w.block)*core.BlockSize, core.BlockSize); !bytes.Equal(got, fill(core.BlockSize, w.v)) {
						t.Errorf("block %d reads %x, want %x", w.block, got[0], w.v)
					}
				}
				for _, a := range r.asked {
					if got, _ := r.s.Index().Resent(testPool, r.z, 1, 1, 1, a.request); got != a.version {
						t.Errorf("request %d, ordered as %x, sent again finds version %x: it would be applied twice", a.request, a.version, got)
					}
				}
			})
		}
	}
}

// A decision read during replay maps what its PG held, and the index stays whole at what it mapped when replay ends
// holding a recovery of the next interval over it.
func TestARecoveryHeldAfterADecisionLeavesTheWritesItMappedWhole(t *testing.T) {
	t.Parallel()
	r := newRelogRun(t)
	r.put(0, 1, 1)
	r.put(1, 1, 2)
	want, kept := r.s.Newest(testPool, r.z), MakeVersion(2, 9)
	r.sync(r.persist(0, 1, 3, []ChunkVersion{{Chunk: r.z, Version: kept}}))
	r.settleChunk(r.z, r.s.Settled(testPool, r.z))
	r.s.Cover(testPool, r.z, 3)
	r.gated(r.z, 0, fill(core.BlockSize, 3), 3)
	r.settle()
	r.recoverWrite(Request{Pool: testPool, Chunk: r.z, Interval: 3, Gated: true, Ver: kept, Buf: recoveryBuf(r.harness, map[uint16]byte{2: 9})})
	r.settle()
	restart(r.harness)
	if got, _ := r.s.Index().Chunk(testPool, r.z); got.Whole != want || got.Recovered <= kept {
		t.Fatalf("the index holds z as %+v, want it whole at %x under a recovery", got, want)
	}
}

// tear orders a gated write of z of two records and steps until the first is durable and the last is not.
func (r *relogRun) tear(v byte) {
	r.t.Helper()
	n := r.s.maxWrite + 1
	r.writeReq(r.z, 8*core.BlockSize, fill(int(n)*core.BlockSize, v),
		Request{Interval: 2, Gated: true, PGs: 1, Session: 1, Incarnation: 1, Request: uint64(v), Oldest: 1})
	for {
		pending := r.s.chunks[r.s.chunkOf[PoolChunk{testPool, r.z}]].pending
		items := r.s.ops[pending[len(pending)-1]].items
		first, last := items[0].state == itemDurable && items[1].state == itemDurable, items[len(items)-1].state == itemDurable
		if first && !last {
			return
		}
		if last || !r.step() {
			r.t.Fatal("the write was not torn")
		}
	}
}

// A recovery under a version from before the decision is applied where replay reads it, and nothing holds it. A write
// a crash tore above it leaves the disk whole at the recovery, as peering must hear: the kept version is on this disk.
func TestAWriteTornAboveARecoveryLeavesTheRecoveryWhole(t *testing.T) {
	t.Parallel()
	kept := MakeVersion(1, 9)
	for _, checkpointed := range []bool{false, true} {
		r := newRelogRun(t, ChunkVersion{Chunk: chunk(3), Version: kept})
		r.s.Cover(testPool, r.z, 2)
		r.refill(map[uint16]byte{0: 9, 1: 9})
		r.commitAll()
		if got := r.s.Whole(testPool, r.z); got != kept {
			t.Fatalf("recovered, the disk reports version %x whole, want %x", got, kept)
		}
		if checkpointed {
			r.checkpoint()
		}
		r.tear(1)
		r.queue = r.queue[:0]
		restart(r.harness)
		if got := r.s.Whole(testPool, r.z); got != kept {
			t.Errorf("checkpointed=%v: after the restart the disk reports version %x whole, want %x", checkpointed, got, kept)
		}
		r.decide()
		if got := r.s.Whole(testPool, r.z); got != kept {
			t.Errorf("checkpointed=%v: decided, the disk reports version %x whole, want %x", checkpointed, got, kept)
		}
		if got := r.readNow(r.z, 0, core.BlockSize); got[0] != 9 {
			t.Errorf("checkpointed=%v: block 0 reads %x, want the recovery's 9", checkpointed, got[0])
		}
	}
}

// chunkOfOtherPG is a chunk outside z's PG of a pool of two.
func (r *relogRun) chunkOfOtherPG() core.ChunkID {
	for i := uint32(100); ; i++ {
		if c := chunk(i); core.PGIndexOf(c.Hash(), 2) != core.PGIndexOf(r.z.Hash(), 2) {
			return c
		}
	}
}

// A decision settles a write logged again and the newer one that overwrote it, and a checkpoint keeps both in the
// index while another PG's undecided write holds the replay point before the copy. The restart reads the copy of the
// older write, of an interval before the index's decision, which must not cover the newer write.
func TestARestartLeavesOutACopyOfAWriteItsIndexHoldsDecided(t *testing.T) {
	t.Parallel()
	for _, whole := range []bool{false, true} {
		r := newRelogRun(t)
		r.hold = r.chunkOfOtherPG()
		r.put(0, 2, 1)
		r.half()
		r.put(0, 1, 2)
		r.replayFrom()
		r.agePastWindow(MakeVersion(2, 1), 0)
		if whole {
			r.agePastWindow(MakeVersion(2, 1), 1)
		}
		newest := r.s.Newest(testPool, r.z)
		r.commitAll()
		r.sync(r.persist(core.PGIndexOf(r.z.Hash(), 2), 2, 3, nil))
		r.settleChunk(r.z, r.s.Settled(testPool, r.z))
		r.checkpoint()
		restart(r.harness)
		if got := r.s.Whole(testPool, r.z); got != newest {
			t.Errorf("whole=%v: after the restart the disk reports version %x whole, want %x", whole, got, newest)
		}
		for b, v := range []byte{2, 1} {
			if got := r.readNow(r.z, uint32(b)*core.BlockSize, core.BlockSize); !bytes.Equal(got, fill(core.BlockSize, v)) {
				t.Errorf("whole=%v: block %d reads %x, want %x", whole, b, got[0], v)
			}
		}
	}
}

// A recovery above two mapped writes, the older logged again, is held through two restarts with a checkpoint between
// them: the second restart still leaves out the older write's copy, which the index maps under the newer one.
func TestASecondRestartUnderAHeldRecoveryLeavesOutWhatTheIndexMaps(t *testing.T) {
	t.Parallel()
	r := newRelogRun(t, ChunkVersion{Chunk: chunk(3), Version: MakeVersion(1, 9)})
	r.s.Cover(testPool, r.z, 2)
	r.put(0, 2, 1)
	r.half()
	r.put(0, 1, 2)
	r.replayFrom()
	r.agePastWindow(MakeVersion(2, 1), 1)
	r.commitAll()
	r.checkpoint()
	r.refill(map[uint16]byte{0: 9, 1: 9, 2: 9})
	restart(r.harness)
	r.checkpoint()
	for range 30 {
		// The replay point did not move, so a new segment header must name this checkpoint.
		r.other()
		r.settle()
	}
	restart(r.harness)
	r.decide()
	for b, v := range []byte{2, 1, 9} {
		if got := r.readNow(r.z, uint32(b)*core.BlockSize, core.BlockSize); !bytes.Equal(got, fill(core.BlockSize, v)) {
			t.Errorf("block %d reads %x, want %x", b, got[0], v)
		}
	}
}
