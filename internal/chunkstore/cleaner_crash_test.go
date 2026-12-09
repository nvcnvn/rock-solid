package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

var cleanChunks = []core.ChunkID{chunk(1), chunk(2), chunk(3)}

// cleanerWorkload overwrites and punches blocks of three chunks, now and then a whole chunk or
// under a new snapshot epoch, with operations pipelined behind a few disk actions at a time, so writes land
// while the cleaner copies, and merges run as the daemon would run them. With slot set, for a disk
// of chunk-sized segments, it writes 8 blocks where it would write one and a whole chunk one
// operation in 40, and sets *slot once the cleaner frees a segment while a chunk slot is in use.
func cleanerWorkload(h *harness, r *core.Rand, ops int, slot *bool) {
	var epoch uint64
	for range ops {
		c := cleanChunks[r.Below(uint64(len(cleanChunks)))]
		b := uint32(r.Below(48))
		freed := h.s.CleanStats().Freed
		switch k := r.Below(40); {
		case k < 3:
			h.punch(c, b*core.BlockSize, core.BlockSize, epoch)
		case k == 3:
			epoch++
		case k == 4:
			h.punch(c, 0, core.ChunkSize, epoch)
		case k == 5 && slot != nil:
			h.write(c, 0, pattern(r.Uint64(), core.ChunkSize), epoch)
		default:
			data := make([]byte, core.BlockSize)
			if slot != nil {
				data = make([]byte, 8*core.BlockSize)
			}
			r.Fill(data)
			h.write(c, b*core.BlockSize, data, epoch)
		}
		for range r.Below(4) {
			h.step()
		}
		if r.Chance(1, 8) {
			h.settle()
		}
		if slot != nil && h.s.CleanStats().Freed > freed && len(h.s.Log().SlotsInUse(nil)) > 0 {
			*slot = true
		}
	}
	h.settle()
}

// cleanerCrash runs the workload on the small disk, cleaning as it fills, crashes it at a seeded
// action with a seeded share of unflushed blocks landing, recovers and rebuilds the
// index twice, the second time after the cleaner has moved blocks again, checking the store's
// invariants throughout. A quarter of the seeds take the results of the cleaner's jobs late,
// after other events. plant is planted throughout. It returns the blocks the cleaner freed before
// the crash and the first violation.
func cleanerCrash(t *testing.T, seed uint64, plant plants) (int, error) {
	_, freed, err := cleanerCrashLog(t, seed, plant, disklog.Plants{}, nil)
	return freed, err
}

// cleanerCrashLog is cleanerCrash with the log's planted bugs logPlant too, returning its harness;
// with slot set, on a small disk with chunk slots, the workload writing whole chunks and setting
// *slot as cleanerWorkload does.
func cleanerCrashLog(t *testing.T, seed uint64, plant plants, logPlant disklog.Plants, slot *bool) (*harness, int, error) {
	r := core.NewRand(seed)
	cfg := cleanConfig()
	cfg.Log.Plants = logPlant
	geo := cleanGeo
	if slot != nil {
		geo = cleanSlotGeo
	}
	h := newHarnessOn(t, cfg, geo)
	h.merging, h.catch = true, true
	h.s.plant, h.plant = plant, plant
	if seed%4 == 3 {
		h.late = core.NewRand(^seed)
	}
	h.oracle = sim.NewOracle[writtenRecord](0, newStoreModel())
	h.crashAt = int(r.Range(200, 4000))
	if err := violated(func() {
		crashes(func() {
			cleanerWorkload(h, r, 700, slot)
			panic(errCrash)
		})
	}); err != nil {
		return h, 0, err
	}
	freed := h.s.CleanStats().Freed
	h.disk.CrashRandom(r)
	h.crashAt = -1
	h.cfg.CleanFree = 0
	return h, freed, violated(func() {
		if !h.reopen(disklog.ModeOpen) {
			t.Fatalf("seed %d: recovery stopped: %v", seed, h.s.Err())
		}
		h.rebuild()
		h.rebuild()
	})
}

// [property] Crashes at any action of a workload that the cleaner keeps writing on a small disk
// recover what the crash oracle holds: copies durable before their moves applied replay with the
// owner's check, freed and reused segments come back as the table and NextSeq say, and after
// every recovery the usage table equals the index's counts and the log opens its next segment
// past every open sequence on disk. A rebuild of the index after the recovery equals it. Every
// run a freed metadata victim held is rewritten, none taken by an ordinary merge instead. One seed
// in 16 (seeds 2 and 18 of its own) runs on a disk of chunk-sized segments and writes whole chunks
// to chunk slots, and the run fails if its slot seeds, more than one, wrote none.
func TestCleanerSurvivesCrashes(t *testing.T) {
	t.Parallel()
	cleaned, metaFreed := 0, 0
	var slots slotStats
	seeds.Run(t, 0, 20, func(seed uint64) {
		var cleanedSlot bool
		var slot *bool
		if slotSeed(seed, 16) {
			slot = &cleanedSlot
		}
		h, freed, err := cleanerCrashLog(t, seed, plants{}, disklog.Plants{}, slot)
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		if slot != nil {
			slots.add(len(h.slotData) > 0, h.slotReplayed(), cleanedSlot)
		}
		if h.unrewritten > 0 {
			t.Fatalf("seed %d: %d runs of freed metadata victims were merged by ordinary merges rather than rewritten", seed, h.unrewritten)
		}
		if freed > 0 {
			cleaned++
		}
		metaFreed += h.metaFreed
	})
	t.Logf("%d metadata victims freed and charged their rewrites", metaFreed)
	slots.check(t)
	if seeds.Default() && cleaned < 10 {
		t.Fatalf("the cleaner freed a segment before the crash in only %d of 20 seeds", cleaned)
	}
}

// Seed 329 of TestCleanerSurvivesCrashes: with the guard charging runs at their bytes rather
// than at the records their pieces take, the cleaner kept rewriting metadata segments into new
// ones as full after recovery, and the store never settled.
func TestCleanerCrashSeed329Settles(t *testing.T) {
	t.Parallel()
	if _, err := cleanerCrash(t, 329, plants{}); err != nil {
		t.Fatal(err)
	}
}

// Seed 448 of TestCleanerSurvivesCrashes: with the guard not charging the record a segment's end
// cuts in two, copying victims of 13 live blocks filled a 16-block segment each, and the cleaner
// copied after recovery without end.
func TestCleanerCrashSeed448Settles(t *testing.T) {
	t.Parallel()
	if _, err := cleanerCrash(t, 448, plants{}); err != nil {
		t.Fatal(err)
	}
}

// Seed 277 of TestCleanerSurvivesCrashes: a write fails with NoSpace when the store finds no
// victim, and the event that failed it then starts a pass on segments its durable LSN made
// cleanable, so a pass running when the reply comes is no victim the write could have waited for.
func TestCleanerCrashSeed277FailsWritesWithNoVictim(t *testing.T) {
	t.Parallel()
	if _, err := cleanerCrash(t, 277, plants{}); err != nil {
		t.Fatal(err)
	}
}

// Seed 762 of TestCleanerSurvivesCrashes: a pass on a metadata segment marks its runs for a
// rewrite and ends, freeing nothing until the rewrite's pieces die; writes waiting for room then
// fail with NoSpace, and the segment, already taken, is no victim the cleaner could run again.
func TestCleanerCrashSeed762TakesAMetadataVictimOnce(t *testing.T) {
	t.Parallel()
	if _, err := cleanerCrash(t, 762, plants{}); err != nil {
		t.Fatal(err)
	}
}

// Seed 8485 of TestCleanerSurvivesCrashes: the cleaner finds no victim at a durable LSN, then a
// checkpoint opens a segment from the reserve and closes the metadata segment it filled, which is
// a victim at that same LSN; writes waiting for room must not fail with NoSpace while it waits.
func TestCleanerCrashSeed8485TakesASegmentItsLaneClosed(t *testing.T) {
	t.Parallel()
	if _, err := cleanerCrash(t, 8485, plants{}); err != nil {
		t.Fatal(err)
	}
}

// Seed 7146 of TestCleanerSurvivesCrashes: at the reserve of 8, under the formula's 11, a stall
// checkpoint took every free segment and kept a piece in flight, and the store stalled for good.
func TestCleanerCrashSeed7146BeginsNoStallCheckpointUnderTheFormulaReserve(t *testing.T) {
	t.Parallel()
	if _, err := cleanerCrash(t, 7146, plants{}); err != nil {
		t.Fatal(err)
	}
}

// Seed 23362 of TestCleanerSurvivesCrashes: a whole-chunk write with no slot free, cut into
// records, fails for want of room while its freeze is in a round; a write submitted meanwhile
// takes the next version, and the failed write, once its freeze resolves, must not give its
// number back below it.
func TestCleanerCrashSeed23362KeepsALaterWritesVersion(t *testing.T) {
	t.Parallel()
	var slot bool
	if _, _, err := cleanerCrashLog(t, 23362, plants{}, disklog.Plants{}, &slot); err != nil {
		t.Fatal(err)
	}
}

// Seeds 36008 and 34434 of TestCleanerSurvivesCrashes (issue #99): the store fails writes waiting
// for room with no victim, and the same event then makes one, which it had not when it failed
// them: at 36008 a step checkpoint, no longer held behind the stall, opens a metadata segment and
// closes the one it filled; at 34434 durable writes the failed ones held back map, and the blocks
// they overwrite stop counting live, so a data segment passes the net-gain guard. Seed 34434 is
// a slot seed.
func TestCleanerCrashSeedsFailWritesBeforeTheirEventMakesAVictim(t *testing.T) {
	t.Parallel()
	if _, err := cleanerCrash(t, 36008, plants{}); err != nil {
		t.Fatal(err)
	}
	var slot bool
	if _, _, err := cleanerCrashLog(t, 34434, plants{}, disklog.Plants{}, &slot); err != nil {
		t.Fatal(err)
	}
}

// Planted violation: a cleaner that counts as a victim only a pass it has just started fails
// writes waiting for room while an older pass still copies, as at seed 12, and invNoSpace names it.
func TestFailingWritesWhileAPassRunsBreaksNoSpace(t *testing.T) {
	t.Parallel()
	budget := seeds.Budget{Seeds: plantBudget}
	if n := seeds.For(4, 99); !seeds.Catch(t, &budget, 12, n, func(seed uint64) (bool, error) {
		_, err := cleanerCrash(t, seed, plants{newPassOnly: true})
		return violationOf(err) == invNoSpace, err
	}) {
		t.Fatalf("no seed of %d from 12 broke %q", n, invNoSpace)
	}
}

// Planted violations of the log's bookkeeping, each named by invNamed at the seed given, since the
// harness decodes the named manifest and each segment's records from the writes it saw rather
// than from the log: run pieces dropped before a header names the manifest that dropped them,
// the cleaner ignoring the replay points, a live manifest keeping only the newest entry of its
// chain, and recovery forgetting each segment's newest LSN. Read from the log, the last two showed
// only as a corrupt log, at seeds 34 and 0.
func TestPlantedLogBugsBreakNamed(t *testing.T) {
	t.Parallel()
	budget := seeds.Budget{Seeds: plantBudget}
	for _, c := range []struct {
		name  string
		plant disklog.Plants
		seed  uint64
		n     int
	}{
		{"PiecesDeadAtOnce", disklog.Plants{PiecesDeadAtOnce: true}, 0, seeds.For(50, 99)},
		{"CleanableIgnoresReplay", disklog.Plants{CleanableIgnoresReplay: true}, 6, seeds.For(39, 99)},
		{"LiveChainNewestOnly", disklog.Plants{LiveChainNewestOnly: true}, 0, seeds.For(44, 99)},
		{"RecoveryForgetsNewest", disklog.Plants{RecoveryForgetsNewest: true}, 1, seeds.For(18, 99)},
	} {
		t.Run(c.name, func(t *testing.T) {
			if !seeds.Catch(t, &budget, c.seed, c.n, func(seed uint64) (bool, error) {
				_, _, err := cleanerCrashLog(t, seed, plants{}, c.plant, nil)
				return violationOf(err) == invNamed, err
			}) {
				t.Fatalf("no seed of %d from %d broke %q", c.n, c.seed, invNamed)
			}
		})
	}
}

// Planted violation: the net-gain guard charging a metadata victim's rewrite as if it took no
// steps, leaving out each step's record header, extra blobs and manifest, takes victims whose
// rewrites write a segment or more, and invRewrite, counting the blocks they wrote, names it at
// seed 47, the only one of the first 120 it names.
func TestARewriteChargedBelowWhatItWritesBreaksRewrite(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	if n := seeds.For(1, 99); !seeds.Catch(t, &budget, 47, n, func(seed uint64) (bool, error) {
		_, err := cleanerCrash(t, seed, plants{rewriteNoSteps: true})
		return violationOf(err) == invRewrite, err
	}) {
		t.Fatalf("no seed of %d from 47 broke %q", n, invRewrite)
	}
}

// Planted bug: replay mapping a copy's blocks as a write, whether or not a map still stores them
// at the source, brings back a block a later write replaced. A crash of the settled store
// recovers another index than the owner kept, which invReplay names within 50 seeds.
func TestReplayingCopiesAsWritesBreaksReplay(t *testing.T) {
	t.Parallel()
	for seed := range uint64(50) {
		h := newHarnessOn(t, cleanConfig(), cleanGeo)
		h.merging, h.catch = true, true
		cleanerWorkload(h, core.NewRand(seed), 700, nil)
		if h.s.CleanStats().Freed == 0 {
			continue
		}
		h.disk.Crash(func(int, core.LBA) bool { return false })
		h.plant = plants{replayCopyAsWrite: true}
		err := violated(func() { h.reopen(disklog.ModeOpen) })
		if err == nil {
			continue
		}
		if violationOf(err) != invReplay {
			t.Fatalf("seed %d: %v", seed, err)
		}
		t.Logf("seed %d: %v", seed, err)
		return
	}
	t.Fatal("50 seeds replayed copies as writes and no recovery broke an invariant")
}
