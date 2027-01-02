package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// relistedRun checks that no restart lists chunkC again once its listing ended and it was written. The disk holds the chunk at
// 3.1. The PG's decision 4 lists it, unlist ends that, and it is written in interval 5. Another PG's undecided write lies before
// decision 4, so every later replay reads that decision again, over an index that has the write.
func relistedRun(t *testing.T, list func(h *harness, pg uint32), unlist func(h *harness)) {
	cfg := cleanConfig()
	cfg.Log.MaxReplayBytes = 4096 * core.BlockSize
	h := newHarnessWithPool(t, cfg, disklog.Geometry{SegmentBlocks: 64, SegmentCount: 96}, sim.NewPool(64<<20, 0), sim.DefaultDiskSettings())
	h.oracle, h.bytes = sim.NewOracle[writtenRecord](0, newStoreModel()), nil
	for _, i := range []string{invReads, invReplay, invAcked, invVersions, invMove} {
		h.inv.Off(i)
	}
	h.s.SetSessions(SessionTable{Next: 1})
	pg := core.PGIndexOf(chunkC.Hash(), 2)
	decide := func(interval uint32, missing []ChunkVersion) {
		h.sync(h.persist(pg, 2, interval, missing))
		h.settleChunk(chunkC, h.s.Settled(testPool, chunkC))
		h.settle()
	}
	h.sync(h.memberWrite(chunkC, 0, 48, MakeVersion(3, 1), 1))
	h.sync(h.persist(1-pg, 2, 2, nil))
	h.sync(h.persist(pg, 2, 3, nil))
	other := chunk(1)
	for i := uint32(2); core.PGIndexOf(other.Hash(), 2) == pg; i++ {
		other = chunk(i)
	}
	h.gated(other, 0, fill(core.BlockSize, 9), 2)
	h.settle()

	list(h, pg)
	unlist(h)
	if ch, _ := h.s.Index().Chunk(testPool, chunkC); ch.Listed != 0 {
		t.Fatalf("the index holds %+v, still listed before the write", ch)
	}
	decide(5, nil)
	h.sync(h.memberWrite(chunkC, 0, 1, MakeVersion(5, 1), 7))
	decide(6, nil)
	h.s.beginCheckpoint(&h.ctx, true, &h.out)
	h.take()
	h.settle()
	for v := range uint32(8) { // A restart loads the checkpoint once the header of a segment opened since names it.
		h.sync(h.memberWrite(chunk(900), 0, 32, MakeVersion(1, v+1), 0x40))
	}
	for k := range uint32(2) {
		restartServing(h)
		decide(7+k, nil)
		if ch, _ := h.s.Index().Chunk(testPool, chunkC); ch.Listed != 0 || ch.Whole != MakeVersion(5, 1) {
			t.Errorf("restart %d: the index holds %+v, want it whole at 5.1 and not listed", k+1, ch)
		}
		id := h.read(chunkC, 0, core.BlockSize)
		h.settle()
		if rp := h.replies[id]; rp.Err != nil {
			t.Errorf("restart %d: the chunk's first block: %v", k+1, rp.Err)
		} else {
			h.pool.Free(rp.Buf)
		}
	}
}

func TestAGivenUpChunkWrittenSinceIsNotListedAgain(t *testing.T) {
	relistedRun(t, func(h *harness, pg uint32) {
		h.sync(h.persist(pg, 2, 4, []ChunkVersion{{Chunk: chunkC, Version: MakeVersion(3, 2)}}))
	}, func(h *harness) {
		id := h.id()
		h.s.Revert(&h.ctx, id, testPool, chunkC, 4, &h.out)
		h.take()
		h.sync(id)
	})
}

// A chunk whose copy was ahead of the version the PG kept is listed until the disk restarts, which finds it whole at that version.
func TestAChunkThatWasAheadAndWrittenSinceIsNotListedAgain(t *testing.T) {
	relistedRun(t, func(h *harness, pg uint32) {
		h.sync(h.memberWrite(chunkC, 0, 1, MakeVersion(3, 2), 5))
		h.sync(h.persist(pg, 2, 4, []ChunkVersion{{Chunk: chunkC, Version: MakeVersion(3, 1)}}))
		h.settleChunk(chunkC, h.s.Settled(testPool, chunkC))
	}, restartServing)
}

// A give-up of earlier intervals that lands once a later decision listed the chunk leaves that listing, also where the chunk was written
// in between.
func TestALateGiveUpLeavesALaterListing(t *testing.T) {
	h := newHarness(t, testConfig())
	h.s.SetSessions(SessionTable{Next: 1})
	h.inv.Off(invVersions)
	pg := core.PGIndexOf(chunkC.Hash(), 2)
	h.sync(h.persist(pg, 2, 5, nil))
	h.sync(h.memberWrite(chunkC, 0, 4, MakeVersion(5, 1), 1))
	h.sync(h.persist(pg, 2, 6, []ChunkVersion{{Chunk: chunkC, Version: MakeVersion(5, 2)}}))
	h.settleChunk(chunkC, h.s.Settled(testPool, chunkC))
	id := h.id()
	h.s.Revert(&h.ctx, id, testPool, chunkC, 4, &h.out)
	h.take()
	h.sync(id)
	if ch, _ := h.s.Index().Chunk(testPool, chunkC); ch.Listed != MakeVersion(5, 2) || ch.ListedIn != 6 {
		t.Fatalf("the index holds %+v, want it listed for 5.2 by interval 6", ch)
	}
}

// A disk that holds a write of the decision's own interval, which the decision dropped, stays listed through a restart.
func TestAChunkAheadByItsDecisionsOwnIntervalStaysListed(t *testing.T) {
	h := newRecoveryHarness(t)
	h.sync(h.memberWrite(chunkC, 0, 4, MakeVersion(4, 2), 1))
	h.sync(h.persist(0, 1, 4, []ChunkVersion{{Chunk: chunkC, Version: MakeVersion(4, 1)}}))
	for k := range 2 {
		if ch, _ := h.s.Index().Chunk(testPool, chunkC); ch.Listed != MakeVersion(4, 1) || !ch.Ahead {
			t.Fatalf("after %d restarts the index holds %+v, want it listed for 4.1", k, ch)
		}
		restartServing(h)
	}
}
