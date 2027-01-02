package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// missesAWrite is a disk of PG pg's chunkC that lost the record of write 3.2, over block 0, and holds 3.3, over block 1, logged after it. Its
// restart found the loss and doubts the chunk, which interval 4 then lists at version listed.
func missesAWrite(t *testing.T, pl plants, listed uint64, givenUp bool) *stateRun {
	t.Helper()
	cfg := cleanConfig()
	cfg.Log.MaxReplayBytes = 4096 * core.BlockSize
	h := newHarnessWithPool(t, cfg, disklog.Geometry{SegmentBlocks: 64, SegmentCount: 96}, sim.NewPool(64<<20, 0), sim.DefaultDiskSettings())
	h.oracle, h.bytes = sim.NewOracle[writtenRecord](0, newStoreModel()), nil
	h.plant, h.s.plant, h.s.ix.plant = pl, pl, &h.s.plant
	for _, i := range []string{invReads, invReplay, invAcked, invVersions, invMove} {
		h.inv.Off(i)
	}
	h.s.SetSessions(SessionTable{Next: 1})
	r := &stateRun{harness: h, blocks: 4, pg: core.PGIndexOf(chunkC.Hash(), 2), interval: 4}
	h.sync(h.persist(r.pg, 2, 3, nil))
	h.sync(h.memberWrite(chunkC, 0, 4, MakeVersion(3, 1), 1))
	h.sync(h.memberWrite(chunkC, 0, 1, MakeVersion(3, 2), 2))
	lost, _ := h.s.Index().Lookup(testPool, chunkC, 0)
	h.sync(h.memberWrite(chunkC, 1, 1, MakeVersion(3, 3), 3))
	r.fill(8) // The lost record is not the log's last.
	loseHeader(h.disk, lost.Header, sim.DamageRead)
	restartServing(h)
	if !r.inDoubt() {
		t.Fatal("the restart found no lost record")
	}
	d := disklog.DecisionEntry(testPool, r.pg, 2, r.interval)
	d.Last = givenUp
	id := h.id()
	h.s.persist(&h.ctx, id, d, []ChunkVersion{{Chunk: chunkC, Version: listed}}, nil, &h.out)
	h.take()
	h.sync(id)
	h.settleChunk(chunkC, h.s.Settled(testPool, chunkC))
	h.settle()
	return r
}

func (r *stateRun) entry() Chunk {
	ch, _ := r.s.ix.Chunk(testPool, chunkC)
	return ch
}

var betweenSteps = map[string]func(r *stateRun){
	"nothing":                       func(*stateRun) {},
	"a restart":                     func(r *stateRun) { restartServing(r.harness) },
	"a checkpoint":                  func(r *stateRun) { r.checkpoint() },
	"a checkpoint, a restart":       func(r *stateRun) { r.checkpoint(); restartServing(r.harness) },
	"two restarts":                  func(r *stateRun) { restartServing(r.harness); restartServing(r.harness) },
	"a restart inside a checkpoint": func(r *stateRun) { r.s.beginCheckpoint(&r.ctx, true, &r.out); r.take(); restartServing(r.harness) },
}

// A copy that misses a write is not called whole by the first give-up after the decision that listed it: the chunk stays listed at the version the
// disk holds of it. The next one takes it as it is, unless a restart between them read the lost record again, which starts over.
func TestAGiveUpPastADecisionKeepsNoCopyThatMissesAWrite(t *testing.T) {
	t.Parallel()
	held := MakeVersion(3, 3)
	for name, between := range betweenSteps {
		for _, listed := range []uint64{MakeVersion(3, 4), held} {
			r := missesAWrite(t, plants{}, listed, false)
			var reread []bool
			between(r)
			for again := true; again; {
				if r.revert(); r.entry().Listed != held {
					t.Fatalf("%s, listed at %#x: after a first give-up: %+v, want it listed at %#x", name, listed, r.entry(), held)
				}
				if len(reread) < 2 {
					between(r)
				}
				again = r.inDoubt()
				reread = append(reread, again)
				r.decide(held)
			}
			if r.revert(); r.entry().Listed != 0 || r.entry().Whole != held {
				t.Errorf("%s, listed at %#x: after the last give-up the disk holds %+v, want %#x whole", name, listed, r.entry(), held)
			}
			if want := name != "nothing" && name != "a checkpoint" && name != "a checkpoint, a restart"; reread[0] != want {
				t.Errorf("%s, listed at %#x: a restart read the lost record again: %v, want %v", name, listed, reread[0], want)
			}
		}
	}
}

// With decisionEndsLost the first give-up calls the copy whole, as does one of a PG an operator gave up whole before, who was told of it then.
func TestADecisionEndsTheDoubtOfACopyOnlyOnceAnOperatorKnows(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		pl      plants
		givenUp bool
	}{"decisionEndsLost": {plants{decisionEndsLost: true}, false}, "the PG given up before": {plants{}, true}} {
		r := missesAWrite(t, tc.pl, MakeVersion(3, 3), tc.givenUp)
		if r.revert(); r.entry().Listed != 0 {
			t.Errorf("%s: the first give-up leaves the chunk listed: %+v", name, r.entry())
		}
	}
}

// A refill replaces the copy, and with it the doubt: one give-up of a later listing takes the chunk back to what the refill brought.
func TestARefillEndsTheDoubtALostRecordLeft(t *testing.T) {
	t.Parallel()
	for name, between := range betweenSteps {
		r := missesAWrite(t, plants{}, MakeVersion(3, 4), false)
		r.listed = MakeVersion(3, 4)
		r.sync(r.refill())
		between(r)
		again := r.inDoubt() // A restart read the lost record again, and doubts the refill too.
		r.decide(MakeVersion(3, 5))
		if again {
			r.revert()
			r.decide(MakeVersion(3, 5))
		}
		r.revert()
		if r.entry().Listed != 0 || r.entry().Whole != MakeVersion(3, 4) {
			t.Errorf("%s: after the give-up the disk holds %+v, want %#x whole", name, r.entry(), MakeVersion(3, 4))
		}
	}
}
