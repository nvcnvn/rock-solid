package chunkstore

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

const refillBlocks = 48

// tornRefill is a store that holds chunkC whole at kept and lists it for want, whose refill of want, several records long,
// a crash cut off after steps steps; done reports a refill that was answered before.
func tornRefill(t *testing.T, kept, want uint64, steps int, plant plants) (h *harness, done bool) {
	h = newRecoveryHarness(t)
	h.plant, h.s.plant = plant, plant
	for _, i := range []string{invReads, invReplay, invAcked, invVersions} {
		h.inv.Off(i)
	}
	h.bytes = nil
	h.sync(h.memberWrite(chunkC, 0, refillBlocks, kept, 1))
	h.sync(h.persist(0, 1, 4, []ChunkVersion{{Chunk: chunkC, Version: want}}))
	id := h.recoverWrite(refillOf(h, want))
	for range steps {
		if _, done = h.replies[id]; done || !h.step() {
			break
		}
	}
	restartServing(h)
	return h, done
}

func refillOf(h *harness, want uint64) Request {
	img := map[uint16]byte{}
	for b := range uint16(refillBlocks) {
		img[b] = 2
	}
	return Request{Pool: testPool, Chunk: chunkC, HasVer: true, Ver: want, Interval: 4, Buf: recoveryBuf(h, img)}
}

// holdsWhole reports whether the store holds chunkC at version v whole and unlisted, offers recovery that version, and
// reads every block of it as b.
func holdsWhole(h *harness, v uint64, b byte) error {
	if ch, _ := h.s.Index().Chunk(testPool, chunkC); ch.Version != v || ch.Whole != v || ch.Listed != 0 {
		return fmt.Errorf("the index holds %+v, want %#x whole", ch, v)
	}
	id := h.id()
	h.s.Read(&h.ctx, Request{Pool: testPool, ID: id, Chunk: chunkC, Len: core.ChunkSize, Recover: true}, &h.out)
	h.take()
	h.settle()
	r := h.reply(id)
	if r.Err != nil {
		return r.Err
	}
	h.pool.Free(r.Buf)
	if r.Version != v {
		return fmt.Errorf("a recovery read gives version %#x, want %#x", r.Version, v)
	}
	for i := range uint32(refillBlocks) {
		if got := h.readNow(chunkC, i*core.BlockSize, core.BlockSize); !bytes.Equal(got, fill(core.BlockSize, b)) {
			return fmt.Errorf("block %d reads %d, want %d", i, got[0], b)
		}
	}
	return nil
}

// A disk holds version 1 of a chunk whole and lists it for version 2; a crash cuts its refill of 2 off at any point, and the
// other holders of 2 are lost. The give-up then brings back version 1, whole: the disk offers it to recovery, and serves its bytes.
func TestAGiveUpPastATornRefillBringsBackTheWholeVersionBelow(t *testing.T) {
	t.Parallel()
	kept, want := MakeVersion(3, 1), MakeVersion(3, 2)
	for steps := 0; ; steps++ {
		h, done := tornRefill(t, kept, want, steps, plants{})
		if done {
			if steps < 3 {
				t.Fatalf("the refill took %d steps, too few to be cut off", steps)
			}
			return
		}
		h.sync(h.persist(0, 1, 5, []ChunkVersion{{Chunk: chunkC, Version: want}}))
		id := h.id()
		h.s.Revert(&h.ctx, id, testPool, chunkC, 5, &h.out)
		h.take()
		h.sync(id)
		v, b := kept, byte(1)
		if ch, _ := h.s.Index().Chunk(testPool, chunkC); ch.Recovered == want {
			v, b = want, 2 // The crash came past the refill's last record, before its answer.
		}
		for _, when := range []string{"after the give-up", "after another restart"} {
			if err := holdsWhole(h, v, b); err != nil {
				t.Fatalf("cut off after %d steps, %s: %v", steps, when, err)
			}
			restartServing(h)
		}
	}
}

// A refill sent again after a crash cut it off makes the chunk whole at its version, across another restart too.
func TestARefillSentAgainPastATornOneIsWhole(t *testing.T) {
	t.Parallel()
	kept, want := MakeVersion(3, 1), MakeVersion(3, 2)
	for steps := 0; ; steps++ {
		h, done := tornRefill(t, kept, want, steps, plants{})
		if done {
			return
		}
		h.sync(h.recoverWrite(refillOf(h, want)))
		for _, when := range []string{"after the refill", "after another restart"} {
			if err := holdsWhole(h, want, 2); err != nil {
				t.Fatalf("cut off after %d steps, %s: %v", steps, when, err)
			}
			restartServing(h)
		}
	}
}

// With mapTornRefill a crash at some point of the refill leaves a mix: the chunk is at the refill's version and holds only the one below whole.
func TestAPlantedTornRefillLosesTheVersionBelow(t *testing.T) {
	t.Parallel()
	kept, want := MakeVersion(3, 1), MakeVersion(3, 2)
	for steps := 0; ; steps++ {
		h, done := tornRefill(t, kept, want, steps, plants{mapTornRefill: true})
		if done {
			t.Fatal("no crash point leaves a mix with the bug planted")
		}
		if ch, _ := h.s.Index().Chunk(testPool, chunkC); ch.Version == want && ch.Whole == kept {
			return
		}
	}
}

// The end of one version maps nothing of another: a part of a torn refill of 3.2 stays out of the chunk when a write of it ends at 3.3.
func TestTheEndOfAVersionMapsNoPartOfAnother(t *testing.T) {
	t.Parallel()
	for steps := 0; ; steps++ {
		h, done := tornRefill(t, MakeVersion(3, 1), MakeVersion(3, 2), steps, plants{})
		if done {
			return
		}
		h.sync(h.memberWrite(chunkC, 0, 1, MakeVersion(3, 3), 3))
		if ch, _ := h.s.Index().Chunk(testPool, chunkC); ch.Recovered != 0 {
			continue // The crash came past the refill's last record, before its answer.
		}
		restartServing(h)
		for b, want := range map[uint16]byte{0: 3, 1: 1, refillBlocks - 1: 1} {
			if e, _ := h.s.ix.Lookup(testPool, chunkC, b); h.disk.Read(e.BlockLBA(b), 1)[0] != want {
				t.Errorf("cut off after %d steps: block %d lies at %+v, which does not hold %d", steps, b, e, want)
			}
		}
	}
}

// An acknowledged write of several records below its PG's decision is whole after a restart: its last entry ends it, as no refill's end does.
func TestAWriteOfSeveralRecordsBelowTheDecisionIsKept(t *testing.T) {
	t.Parallel()
	h := newRecoveryHarness(t)
	for _, i := range []string{invReads, invReplay, invAcked, invVersions} {
		h.inv.Off(i)
	}
	h.bytes = nil
	h.sync(h.persist(0, 1, 4, nil))
	h.sync(h.memberWrite(chunkC, 0, refillBlocks, MakeVersion(3, 1), 1))
	restartServing(h)
	if err := holdsWhole(h, MakeVersion(3, 1), 1); err != nil {
		t.Fatal(err)
	}
}
