package chunkstore

import (
	"cmp"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// refillState is where a refill of a chunk stands in the log when the disk restarts: when the last checkpoint was made, how the refill
// ended, and what came after it.
type refillState struct {
	ckpt, end, then string
	// pinned has an undecided write of another PG hold the replay point before the refill, so that the checkpoint's index is newer than
	// the records replayed; slot has the chunk whole in a chunk slot before the refill.
	pinned, slot bool
}

var (
	ckptStates = []string{"before the refill", "inside it", "after it", "after what followed"}
	endStates  = []string{"ended", "torn", "end lost", "first lost", "middle lost"}
	thenStates = []string{"nothing", "a decision", "a later listing", "a give-up", "a give-up and a write", "a write"}
)

func refillStates() (all []refillState) {
	for _, c := range ckptStates {
		for _, e := range endStates {
			for _, n := range thenStates {
				for i := range 4 {
					all = append(all, refillState{c, e, n, i&1 == 0, i&2 != 0})
				}
			}
		}
	}
	return all
}

// stateRun is a disk that holds chunkC at 3.1 as 1s, lists it for 3.2, which is 2s, and may write block 0 as 7s after.
type stateRun struct {
	*harness
	blocks   uint16
	pg       uint32
	interval uint32
	filled   uint32
	// whole, base and listed are what the disk is to hold: its whole version, the byte of that version's blocks, 7 at block 0 once
	// wrote is set, and the version the chunk is listed for, 0 for none.
	whole, listed uint64
	base          byte
	wrote         bool
}

func (r *stateRun) decide(listed uint64) {
	r.interval++
	var l []ChunkVersion
	if r.listed = listed; listed != 0 {
		l = []ChunkVersion{{Chunk: chunkC, Version: listed}}
	}
	r.sync(r.persist(r.pg, 2, r.interval, l))
	r.settleChunk(chunkC, r.s.Settled(testPool, chunkC))
	r.settle()
}

func (r *stateRun) checkpoint() {
	for range 2 {
		r.settle()
		if !r.s.checkpointing {
			r.s.beginCheckpoint(&r.ctx, true, &r.out)
		}
		r.take()
		r.settle()
		r.fill(2)
	}
}

// fill writes other chunks' blocks, all 0x40.
func (r *stateRun) fill(n int) {
	for range n {
		r.filled++
		r.sync(r.memberWrite(chunk(900), 0, 32, MakeVersion(1, r.filled), 0x40))
	}
}

func (r *stateRun) refill() uint64 {
	img := map[uint16]byte{}
	for b := range r.blocks {
		img[b] = 2
	}
	return r.recoverWrite(Request{Pool: testPool, Chunk: chunkC, HasVer: true, Ver: r.listed, Interval: r.interval, Buf: recoveryBuf(r.harness, img)})
}

// part runs the store until the refill has a record durable and one that is not.
func (r *stateRun) part() {
	for {
		for i := range r.s.ops {
			o := &r.s.ops[i]
			if o.kind != 0 && o.req.Recover && o.left > 0 && o.left < len(o.items) {
				return
			}
		}
		if !r.step() {
			r.t.Fatal("the refill never has one record durable and another not")
		}
	}
}

func (r *stateRun) write() {
	r.sync(r.memberWrite(chunkC, 0, 1, MakeVersion(r.interval, 1), 7))
	r.whole, r.wrote = MakeVersion(r.interval, 1), true
}

func (r *stateRun) revert() {
	id := r.id()
	r.s.Revert(&r.ctx, id, testPool, chunkC, r.interval, &r.out)
	r.take()
	r.sync(id)
	r.listed = 0
}

// check says what is wrong with what the disk holds of the chunk. Of a refill's end that is lost only the bytes are checked: they are a
// version's of the chunk, or the read fails.
func (r *stateRun) check(lost, decided bool) error {
	ch, _ := r.s.ix.Chunk(testPool, chunkC)
	if !lost && ch.Listed != r.listed {
		return fmt.Errorf("the index holds %+v, want it listed for %#x", ch, r.listed)
	}
	if !lost && decided && (ch.Whole != r.whole || ch.Version != r.whole) {
		return fmt.Errorf("the index holds %+v, want %#x whole", ch, r.whole)
	}
	for b := range r.blocks {
		want := r.base
		if b == 0 && r.wrote {
			if want = 7; !decided {
				continue // Held until the next decision.
			}
		}
		if e, _ := r.s.ix.Lookup(testPool, chunkC, b); !lost && (e.LBA == 0 || r.disk.Read(e.BlockLBA(b), 1)[0] != want) {
			return fmt.Errorf("block %d lies at %+v, which does not hold %d", b, e, want)
		}
		if b%16 != 0 || ch.Listed != 0 {
			continue // No read is served of a listed chunk.
		}
		id := r.read(chunkC, uint32(b)*core.BlockSize, core.BlockSize)
		r.settle()
		rp := r.replies[id]
		if rp.Err != nil {
			if !lost {
				return fmt.Errorf("block %d: %w", b, rp.Err)
			}
			continue
		}
		got := r.pool.Bytes(rp.Buf)[0]
		r.pool.Free(rp.Buf)
		if !lost && got != want || got == 0x40 {
			return fmt.Errorf("block %d reads %#x, want %d", b, got, want)
		}
	}
	return nil
}

// inDoubt reports whether the disk says that a lost record may have held something of the chunk.
func (r *stateRun) inDoubt() bool {
	return r.s.LostPG(testPool, r.pg, 2) && slices.ContainsFunc(r.s.ix.Lost(nil), func(e disklog.Entry) bool { return e.Chunk == chunkC })
}

// claims says what is wrong with a chunk the disk holds whole by its own word, not listed nor in doubt: each block is then that version's.
func (r *stateRun) claims() error {
	ch, _ := r.s.ix.Chunk(testPool, chunkC)
	if ch.Listed != 0 || ch.Whole != ch.Version || r.inDoubt() {
		return nil
	}
	base, written := byte(2), ch.Whole == r.whole && r.wrote
	if ch.Whole == r.whole {
		base = r.base
	} else if ch.Whole == MakeVersion(3, 1) {
		base = 1
	}
	for b := range r.blocks {
		want := base
		if b == 0 && written {
			want = 7
		}
		if e, _ := r.s.ix.Lookup(testPool, chunkC, b); e.LBA == 0 || r.disk.Read(e.BlockLBA(b), 1)[0] != want {
			return fmt.Errorf("the disk says it holds %+v, and block %d at %+v does not hold %d", ch, b, e, want)
		}
	}
	return nil
}

// run takes a disk through state st and two restarts, and says what the first wrong restart changed.
func (st refillState) run(t *testing.T, plant plants) error {
	cfg, geo, blocks := cleanConfig(), disklog.Geometry{SegmentBlocks: 64, SegmentCount: 96}, uint16(48)
	if st.slot {
		cfg, geo, blocks = testConfig(), slotGeometry, core.BlocksPerChunk
	}
	cfg.Log.MaxRecordBytes, cfg.Log.MaxReplayBytes = 16*core.BlockSize, 4096*core.BlockSize
	h := newHarnessWithPool(t, cfg, geo, sim.NewPool(64<<20, 0), sim.DefaultDiskSettings()) // A crash leaves the buffers of what it cut off in use.
	h.oracle, h.bytes = sim.NewOracle[writtenRecord](0, newStoreModel()), nil
	h.plant, h.s.plant, h.s.ix.plant = plant, plant, &h.s.plant
	for _, i := range []string{invReads, invReplay, invAcked, invVersions, invMove} {
		h.inv.Off(i)
	}
	h.s.SetSessions(SessionTable{Next: 1})
	r := &stateRun{harness: h, blocks: blocks, pg: core.PGIndexOf(chunkC.Hash(), 2), interval: 3, whole: MakeVersion(3, 1), base: 1}
	h.sync(h.memberWrite(chunkC, 0, blocks, r.whole, 1))
	h.sync(h.persist(1-r.pg, 2, 2, nil))
	r.decide(MakeVersion(3, 2))
	if st.pinned {
		other := chunk(1)
		for i := uint32(2); core.PGIndexOf(other.Hash(), 2) == r.pg; i++ {
			other = chunk(i)
		}
		h.gated(other, 0, fill(core.BlockSize, 9), 2)
		h.settle()
	}
	if st.ckpt == ckptStates[0] {
		r.checkpoint()
	}
	id := r.refill()
	if st.ckpt == ckptStates[1] {
		r.part()
		h.s.beginCheckpoint(&h.ctx, true, &h.out)
		h.take()
	}
	var lost core.LBA
	if st.end == "torn" {
		r.part()
		restartServing(h)
		if err := r.check(false, true); err != nil {
			return fmt.Errorf("the first restart: %w", err)
		}
	} else {
		parts, end := recordsOfRefill(h, func() { h.sync(id) })
		switch st.end {
		case "end lost":
			lost = end
		case "first lost":
			lost = parts[0]
		case "middle lost":
			lost = parts[len(parts)/2]
		}
		r.whole, r.base, r.listed = r.listed, 2, 0
	}
	if st.ckpt == ckptStates[2] {
		r.checkpoint()
	}
	switch st.then {
	case "a decision":
		r.decide(r.listed)
	case "a later listing":
		r.decide(MakeVersion(r.interval, 1))
	case "a give-up", "a give-up and a write":
		r.decide(MakeVersion(r.interval, 1))
		r.revert()
		if st.then == "a give-up and a write" {
			r.decide(0)
			r.write()
		}
	case "a write":
		r.decide(r.listed)
		if r.listed != 0 {
			h.sync(r.refill())
			r.whole, r.base, r.listed = r.listed, 2, 0
		}
		r.write()
	}
	if st.ckpt == ckptStates[3] {
		r.checkpoint()
	}
	if lost != 0 {
		h.clean(int(h.s.sb.SegmentCount) / 2)
		r.fill(20)
		loseHeader(h.disk, lost, sim.DamageRead)
	}
	for k := range 2 {
		restartServing(h)
		for _, decided := range []bool{false, true} {
			if decided {
				if r.inDoubt() { // Peering lists such a copy, or keeps the chunk unfound.
					r.listed = MakeVersion(r.interval, 1)
				}
				r.decide(r.listed)
			}
			if err := cmp.Or(r.check(lost != 0, decided), r.claims()); err != nil {
				return fmt.Errorf("restart %d, decided %v: %w", k+1, decided, err)
			}
		}
	}
	// The chunk is then listed for a version no disk left holds, and an operator gives it up.
	for k := range 2 {
		r.decide(MakeVersion(r.interval, 1))
		if r.revert(); k == 1 || lost == 0 {
			break // The copy is the only one left, taken as it is.
		}
		if err := r.claims(); err != nil {
			return fmt.Errorf("a give-up after the decision: %w", err)
		}
		restartServing(h)
		if err := r.claims(); err != nil {
			return fmt.Errorf("the restart after the give-up: %w", err)
		}
	}
	// Whatever is left of the chunk, the next refill makes it whole.
	r.decide(MakeVersion(r.interval, 1))
	h.sync(r.refill())
	r.whole, r.base, r.listed, r.wrote = r.listed, 2, 0, false
	if err := r.check(false, true); err != nil {
		return fmt.Errorf("the next refill: %w", err)
	}
	return nil
}

// A restart changes nothing the disk holds or lists of a refilled chunk, whatever the refill came to, wherever the newest checkpoint lies, and
// whatever followed.
func TestARestartChangesNothingOfARefilledChunk(t *testing.T) {
	t.Parallel()
	for _, st := range refillStates() {
		if err := st.run(t, plants{}); err != nil {
			t.Errorf("%+v: %v", st, err)
		}
	}
}

// Each rule of the replay taken away changes some state's chunk.
func TestPlantedReplayBugsChangeARefilledChunk(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		plant plants
		st    refillState
	}{
		"parts mapped as read":                 {plants{mapTornRefill: true}, refillState{ckptStates[0], "torn", "nothing", true, false}},
		"parts mapped unless listed":           {plants{partByListing: true}, refillState{ckptStates[3], "torn", "a give-up", true, false}},
		"parts mapped under a later listing":   {plants{partByListing: true}, refillState{ckptStates[3], "torn", "a later listing", true, false}},
		"a give-up left out":                   {plants{giveUpSkipped: true}, refillState{ckptStates[3], "torn", "a give-up and a write", true, false}},
		"a refill with a hole taken for whole": {plants{lostReplayClears: true}, refillState{ckptStates[0], "middle lost", "a decision", true, false}},
	} {
		if err := tc.st.run(t, plants{}); err != nil {
			t.Errorf("%s: with nothing planted: %v", name, err)
		}
		if err := tc.st.run(t, tc.plant); err == nil {
			t.Errorf("%s: no restart changes the chunk", name)
		} else {
			t.Logf("%s: %v", name, err)
		}
	}
}
