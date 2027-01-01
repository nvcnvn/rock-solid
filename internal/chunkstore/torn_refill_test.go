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

func restartServing(h *harness) {
	restart(h)
	h.s.SetSessions(SessionTable{Next: 1})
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

// With mapTornRefill, as a build before #706 was, a crash at some point of the refill leaves neither version whole. The
// give-up then drops the chunk rather than keep the mix: the disk reports no version of it and reads zeros.
func TestAPlantedTornRefillLosesTheVersionBelow(t *testing.T) {
	t.Parallel()
	kept, want, mixed := MakeVersion(3, 1), MakeVersion(3, 2), 0
	for steps := 0; ; steps++ {
		h, done := tornRefill(t, kept, want, steps, plants{mapTornRefill: true})
		if done {
			break
		}
		ch, _ := h.s.Index().Chunk(testPool, chunkC)
		if ch.Version != want || ch.Whole != kept {
			continue
		}
		mixed++
		h.s.plant.mapTornRefill = false
		id := h.id()
		h.s.Revert(&h.ctx, id, testPool, chunkC, 4, &h.out)
		h.take()
		h.sync(id)
		if ch, ok := h.s.Index().Chunk(testPool, chunkC); ok {
			t.Fatalf("cut off after %d steps, the give-up keeps %+v of a mix of two versions", steps, ch)
		}
		if got := h.readNow(chunkC, 0, core.BlockSize); !bytes.Equal(got, fill(core.BlockSize, 0)) {
			t.Fatalf("cut off after %d steps, the dropped chunk reads %d", steps, got[0])
		}
	}
	if mixed == 0 {
		t.Fatal("no crash point leaves a mix with the bug planted")
	}
}
