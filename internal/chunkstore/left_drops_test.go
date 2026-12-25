package chunkstore

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

func leftDropPeer(t *testing.T, h *harness, pg, pgs uint32, z core.ChunkID) ChunkPeer {
	t.Helper()
	got, _ := h.peerState(pg, pgs)
	i := slices.IndexFunc(got, func(p ChunkPeer) bool { return p.Chunk == z })
	if i < 0 {
		return ChunkPeer{Chunk: z}
	}
	return got[i]
}

// leftDropped sets up: decided 2, X at 2.1 on blocks 0-3, Y gated of interval 3 on blocks 0-3, dropped as a left PG.
func leftDropped(t *testing.T, z core.ChunkID, pgs uint32) (*harness, uint64, uint64) {
	return leftDroppedPlant(t, z, pgs, false)
}

func leftDroppedPlant(t *testing.T, z core.ChunkID, pgs uint32, plant bool) (*harness, uint64, uint64) {
	h := newHarness(t, testConfig())
	h.s.plant.leftDropInMemory = plant
	pg := core.PGIndexOf(z.Hash(), pgs)
	h.persist(pg, pgs, 2, nil)
	x := h.sync(h.memberWrite(z, 0, 4, MakeVersion(2, 1), 0x11))
	h.gated(z, 0, fill(4*core.BlockSize, 0x77), 3)
	h.settle()
	y := h.s.Newest(testPool, z)
	if err := h.s.DropLeft(&h.ctx, testPool, z, &h.out); err != nil {
		t.Fatal(err)
	}
	h.take()
	return h, x, y
}

// A later acknowledged partial write W, logged after the rejoin's decision, survives restarts; once the next
// decision settles it, the blocks it did not write read X, never Y. With the plant they read Y.
func TestLeftDropLaterPartialWriteSurvives(t *testing.T) {
	for _, plant := range []bool{false, true} {
		z := chunk(2)
		h, x, y := leftDroppedPlant(t, z, 1, plant)
		if plant {
			h.inv.Off(invReplay)
		}
		h.sync(h.persist(0, 1, 5, nil))
		w := h.sync(h.memberWrite(z, 0, 1, MakeVersion(5, 1), 0xaa))
		restart(h)
		if p := leftDropPeer(t, h, 0, 1, z); p.Whole != w {
			t.Fatalf("plant %v: whole %#x, want W %#x (X %#x Y %#x): %+v", plant, p.Whole, w, x, y, p)
		}
		h.sync(h.persist(0, 1, 6, nil))
		h.settleChunk(z, w)
		for i := range 2 {
			b1 := h.readNow(z, core.BlockSize, 3*core.BlockSize)
			b0 := h.readNow(z, 0, core.BlockSize)
			ok := bytes.Equal(b1, fill(3*core.BlockSize, 0x11)) && bytes.Equal(b0, fill(core.BlockSize, 0xaa))
			if ok == plant {
				t.Fatalf("plant %v pass %d: blocks 1-3 read %x, block 0 %x", plant, i, b1[0], b0[0])
			}
			restart(h)
		}
		if !plant {
			h.holds()
		}
	}
}

// Crash before the image entry is logged: the persist never lands. Replay gates X and Y again (both past decision 2);
// a store whose PG is back (no second DropLeft) reports Y, gated, and a decision listing X drops it for good.
func TestLeftDropCrashBeforeImageLogged(t *testing.T) {
	z := chunk(2)
	h, x, y := leftDropped(t, z, 1)
	restart(h)
	if p := leftDropPeer(t, h, 0, 1, z); p.Logged != y || !slices.Contains(chunksOf(h.s.Unsettled(nil)), z) {
		t.Fatalf("after a restart before the rejoin's persist: %+v, unsettled %v; want Y %#x gated", p, h.s.Unsettled(nil), y)
	}
	if len(h.s.leftDrops) != 0 {
		t.Fatalf("leftDrops survived a restart: %v", h.s.leftDrops)
	}
	h.sync(h.persist(0, 1, 5, []ChunkVersion{{Chunk: z, Version: x}}))
	restart(h)
	if p := leftDropPeer(t, h, 0, 1, z); p.Whole == y || p.Logged >= y {
		t.Fatalf("listed at X then restarted: %+v (Y %#x)", p, y)
	}
	h.holds()
}

// The same crash, but the restarted disk's PG has left again: the replica drops X and Y (both gated now), and the next
// persist pins the drop.
func TestLeftDropCrashBeforeImageThenDropAgain(t *testing.T) {
	z := chunk(2)
	h, _, y := leftDropped(t, z, 1)
	restart(h)
	if err := h.s.DropLeft(&h.ctx, testPool, z, &h.out); err != nil {
		t.Fatal(err)
	}
	h.take()
	h.sync(h.persist(0, 1, 5, nil))
	restart(h)
	if p := leftDropPeer(t, h, 0, 1, z); p.Whole == y || p.Logged >= y {
		t.Fatalf("%+v: Y %#x came back", p, y)
	}
	h.holds()
}

// A crash at each action of the rejoin's persist: Y is either gated again (the marker did not land) or gone (it did),
// never mapped.
func TestLeftDropCrashDuringThePersist(t *testing.T) {
	landed, gated := false, false
	for k := range 12 {
		z := recoveryChunks[0]
		h := newRecoveryHarness(t)
		h.inv.Off(invAcked) // the oracle counts gated Y as acknowledged; the test checks Y itself
		h.persist(0, 1, 2, nil)
		x := h.sync(h.memberWrite(z, 0, 4, MakeVersion(2, 1), 0x11))
		h.gated(z, 0, fill(4*core.BlockSize, 0x77), 3)
		h.settle()
		y := h.s.Newest(testPool, z)
		if err := h.s.DropLeft(&h.ctx, testPool, z, &h.out); err != nil {
			t.Fatal(err)
		}
		h.take()
		base := h.executed
		h.crashIf = func(*core.Action) bool { return h.executed == base+k }
		h.persist(0, 1, 5, nil)
		crashed := crashes(h.settle)
		h.crashIf = nil
		h.disk.Crash(func(int, core.LBA) bool { return false })
		h.recoverStore(disklog.ModeOpen)
		ch, _ := h.s.Index().Chunk(testPool, z)
		isGated := slices.Contains(chunksOf(h.s.Unsettled(nil)), z)
		switch {
		case ch.Whole == y || ch.Version == y:
			t.Fatalf("crash at action %d (crashed %v): Y %#x mapped: %+v", k, crashed, y, ch)
		case isGated:
			gated = true
		case ch.Whole == x:
			landed = true
		default:
			t.Fatalf("crash at action %d: %+v, gated %v", k, ch, isGated)
		}
	}
	if !landed || !gated {
		t.Fatalf("crashes landed the persist %v, left Y gated %v", landed, gated)
	}
}

// Y is the chunk's first version: the disk holds it whole at no version, so the image entry names version 0.
func TestLeftDropLeftDropOfAFirstVersion(t *testing.T) {
	z := chunk(2)
	h := newHarness(t, testConfig())
	h.persist(0, 1, 2, nil)
	h.gated(z, 0, fill(4*core.BlockSize, 0x77), 3)
	h.settle()
	y := h.s.Newest(testPool, z)
	if err := h.s.DropLeft(&h.ctx, testPool, z, &h.out); err != nil {
		t.Fatal(err)
	}
	h.take()
	h.sync(h.persist(0, 1, 5, nil))
	restart(h)
	if p := leftDropPeer(t, h, 0, 1, z); p.Whole != 0 || p.Logged >= y && p.Logged != 0 {
		t.Fatalf("%+v: first version Y %#x came back", p, y)
	}
	h.holds()
}

// Two PGs: a persist of the other PG neither pins nor forgets the drop; the chunk's own PG's persist pins it.
func TestLeftDropPersistOfAnotherPGKeepsTheDropPending(t *testing.T) {
	z := chunk(2)
	const pgs = 2
	pg := core.PGIndexOf(z.Hash(), pgs)
	h, x, y := leftDropped(t, z, pgs)
	h.sync(h.persist(1-pg, pgs, 5, nil))
	if !slices.Contains(h.s.leftDrops, PoolChunk{testPool, z}) {
		t.Fatalf("a persist of PG %d forgot the drop of a chunk of PG %d", 1-pg, pg)
	}
	h.sync(h.persist(pg, pgs, 5, nil))
	restart(h)
	if p := leftDropPeer(t, h, pg, pgs, z); p.Whole != x || p.Logged >= y {
		t.Fatalf("%+v: Y %#x came back over X %#x", p, y, x)
	}
	h.holds()
}

// The peering run with each leaving member crashed as the table removing it is published: restarted, its replay gates
// the writes it logged in the move's interval, which it drops once a table names it in no interval of the PG. The run
// fails if its seeds, more than one, never reach that.
func TestALeftMemberDownAtItsMovesEndKeepsAcknowledgedWrites(t *testing.T) {
	t.Parallel()
	runLeftDown(t, 41, false)
}

// The same run on the real control plane, as TestPeeringKeepsAcknowledgedWritesAcrossPrimariesOnTheRealGroup.
func TestALeftMemberDownAtItsMovesEndKeepsAcknowledgedWritesOnTheRealGroup(t *testing.T) {
	t.Parallel()
	runLeftDown(t, 0, true)
}

// runLeftDown runs the leaving-member variant over the seeds, failing t if a run of its own seeds
// has none drop a left PG's gated writes.
func runLeftDown(t *testing.T, first uint64, real bool) {
	run, left := 0, 0
	seeds.Run(t, first, 10, func(seed uint64) {
		r, err := runPrimaryRunOn(t, seed, nil, true, 2, real, false, true, nil)
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		run++
		if r.leftDrops > 0 {
			left++
		}
	})
	t.Logf("%d seeds, %d with a restarted disk dropping the gated writes of a PG no interval names it in", run, left)
	if seeds.Default() && left == 0 {
		t.Fatalf("none of %d seeds dropped a left PG's gated writes", run)
	}
}

// A disk that never drops the gated writes of a PG it left keeps them past the table naming it in no interval of the PG
// (11 of 60 seeds break it).
func TestALeftPGNeverSettledBreaksItsInvariant(t *testing.T) {
	t.Parallel()
	budget := seeds.Budget{Seeds: plantBudget}
	if n := seeds.For(11, 60); !seeds.Catch(t, &budget, 41, n, func(seed uint64) (bool, error) {
		_, err := runPrimaryRun(t, seed, &peerPlant{invLeftGated, func(r *primaryRun) { r.c.replicaPlants.leftNeverSettles = true }}, true)
		return breaks(err, invLeftGated)
	}) {
		t.Fatalf("leftNeverSettles broke no %q in %d seeds from 41", invLeftGated, n)
	}
}
