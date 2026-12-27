package chunkstore

import (
	"errors"
	"fmt"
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
	r := core.NewRand(sim.Salted(seed))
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
	h.tapeOn()
	h.crashAt = int(r.Range(200, 4000))
	if err := violated(func() {
		crashes(func() {
			cleanerWorkload(h, r, 700, slot)
			panic(errCrash)
		})
	}); err != nil {
		return h, 0, h.sliced(err)
	}
	freed := h.s.CleanStats().Freed
	h.phase("the disk crashes")
	h.disk.CrashRandom(r)
	h.crashAt = -1
	h.cfg.CleanFree = 0
	var err error
	if v := violated(func() {
		if !h.reopen(disklog.ModeOpen) {
			err = fmt.Errorf("recovery stopped: %v", h.s.Err())
			return
		}
		for _, phase := range []string{"the store recovered", "the index rebuilt"} {
			h.phase(phase)
			if _, err = h.tryRebuild(); err != nil {
				return
			}
		}
		err = h.serves(cleanChunks...)
	}); v != nil {
		err = h.sliced(v)
	}
	return h, freed, err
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
	run := func(seed uint64) {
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
	}
	seeds.Run(t, 0, 20, run)
	met := seeds.Meet(t, 20, 10, func() bool { return cleaned >= 10 }, run)
	t.Logf("%d metadata victims freed and charged their rewrites", metaFreed)
	slots.check(t)
	if !met {
		t.Fatalf("the cleaner freed a segment before the crash in only %d seeds", cleaned)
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
	if n := seeds.For(15, 200); !seeds.Catch(t, nil, 12, n, func(seed uint64) (bool, error) {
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

// A metadata victim taken past the net-gain guard, whose runs' rewrites write more blocks than a segment holds, breaks invRewrite once
// it is free.
func TestAVictimTakenPastTheGuardBreaksRewrite(t *testing.T) {
	t.Parallel()
	h, r := steppedStore(t)
	h.catch = true
	seg, _ := markRewrites(t, h)
	h.noteMetaVictim(seg)
	h.merging = true
	err := violated(func() {
		for i := 0; h.s.Log().HoldsPiece(seg) && i < 400; i++ {
			overwrite(h, r, []core.ChunkID{chunk(1), chunk(2)}, 64)
		}
		h.s.cl.passes = append(h.s.cl.passes, &cleanPass{victims: []uint32{seg}})
		h.clean(-1)
		h.holds()
	})
	if violationOf(err) != invRewrite {
		t.Fatalf("a victim that gains nothing broke %v, want %q", err, invRewrite)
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
		cleanerWorkload(h, core.NewRand(sim.Salted(seed)), 700, nil)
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

// Issue #125, seeds 3906 and 536870915378 of TestCleanerSurvivesCrashes: on the small disk filled
// with single-block writes until three segments are free outside the reserve, no segment passes
// the net-gain guard and the cleaner rests. A 45-block overwrite of chunk 10 writes its first
// records, which become durable, and its last finds no room; with no victim the store fails it
// with NoSpace, and only then do its durable records map, so the filler blocks they overwrite
// stop counting live and their segments pass the guard, with the durable LSN where it was. The
// next write waiting for room gets it from the cleaner rather than failing with NoSpace.
func TestBlocksAFailedWriteOverwroteWakeTheCleaner(t *testing.T) {
	t.Parallel()
	h := newHarnessOn(t, cleanConfig(), cleanGeo)
	h.merging = true
	log := h.s.Log()
	h.sync(h.write(chunk(1), 0, fill(48*core.BlockSize, 1), 0))
	for i := 0; log.FreeOutsideReserve() > 3; i++ {
		h.sync(h.write(chunk(uint32(10+i/64)), uint32(i%64)*core.BlockSize, fill(core.BlockSize, byte(i)), 0))
	}
	h.merging = false
	id := h.write(chunk(10), 0, fill(45*core.BlockSize, 1), 0)
	for _, ok := h.replies[id]; !ok; _, ok = h.replies[id] {
		if !h.step() {
			t.Fatal("the overwrite was never answered")
		}
	}
	if err := h.reply(id).Err; !errors.Is(err, disklog.ErrNoSpace) {
		t.Fatalf("the overwrite got %v, want NoSpace once its last record finds no room", err)
	}
	id = h.write(chunk(2), 0, fill(8*core.BlockSize, 2), 0)
	h.settle()
	if err := h.reply(id).Err; err != nil {
		t.Fatalf("a write waiting for room failed with %v while the cleaner had victims", err)
	}
}

// Review of #125: at a reserve of one segment, below the formula's, the cleaner runs only once
// writes wait for room. A pass whose copies find no segment free fails them and frees nothing,
// while overwrites mapped during it left three other segments with nothing live. The pass's end
// rests the cleaner at the durable LSN, over the wake those dying blocks gave it, so the next
// write waiting for room fails with NoSpace though freeing the empty segments copies nothing.
func TestBlocksDyingDuringAPassThatFreesNothingWakeTheCleaner(t *testing.T) {
	t.Parallel()
	cfg := cleanConfig()
	cfg.Log.Reserve, cfg.CleanFree = 1, -1
	h := newHarnessOn(t, cfg, cleanGeo)
	smallOverwrites(h, 1)
}

// With two passes running, the one that finds no victim rests the cleaner while the other still
// runs: a segment it passed over holds 7 live blocks, whose copies with their headers need more
// than the 10 blocks its lane can reach. The other pass then frees a segment, so the copies fit, at the same
// durable LSN and open sequence, and no block dies. A write waiting for room must not fail with
// NoSpace while that segment is a victim.
func TestASegmentAnotherPassFreesWakesTheCleaner(t *testing.T) {
	t.Parallel()
	cfg := cleanConfig()
	cfg.Log.Reserve = 1
	h := newHarnessOn(t, cfg, cleanGeo)
	smallOverwrites(h, 40)
}

// Issue #178, seed 1718735337672 of TestOverwritesOnASmallDiskKeepTheCleanersInvariants: a pass
// frees nothing, its victims' blocks failing their checksums, and while it runs a write becomes
// durable, which can make another segment a victim with no block dying, as a segment header naming
// the newest manifest drops the run pieces a metadata segment held. The pass's end must not rest
// the cleaner at that LSN: with no other event, its next pass frees segments.
func TestTheLogMovingDuringAPassThatFreesNothingWakesTheCleaner(t *testing.T) {
	t.Parallel()
	h := primed(t)
	log := h.s.Log()
	corruptVictims(h)
	was := h.s.CleanStats()
	h.s.cfg.CleanFree, h.s.cl.tried = log.FreeOutsideReserve()+1, false
	h.read(chunk(1), 0, 1)
	for len(h.s.cl.passes) == 0 {
		if !h.step() {
			t.Fatal("no pass started")
		}
	}
	lsn := log.DurableLSN()
	id := h.write(chunk(5), 0, fill(core.BlockSize, 5), 0)
	for _, ok := h.replies[id]; !ok; _, ok = h.replies[id] {
		if !h.step() {
			t.Fatal("the write was never answered")
		}
	}
	if len(h.s.cl.passes) == 0 || log.DurableLSN() == lsn {
		t.Fatalf("the pass ended before the write was durable, the durable LSN at %d of %d", log.DurableLSN(), lsn)
	}
	h.settle()
	if got := h.s.CleanStats(); got.Freed == was.Freed {
		t.Fatalf("the cleaner freed nothing after a pass that freed nothing while the log moved: %+v from %+v", got, was)
	}
}

// smallOverwrites makes 700 writes of 1 to 48 blocks, a third of them single blocks, at random
// offsets of six chunks on the small disk, waiting for each one's reply.
func smallOverwrites(h *harness, seed uint64) {
	r := core.NewRand(sim.Salted(seed))
	for i := range 700 {
		n := 1 + int(r.Below(48))
		if r.Below(3) == 0 {
			n = 1
		}
		c := chunk(uint32(10 + r.Below(6)))
		off := uint32(r.Below(uint64(64-min(n, 63)))) * core.BlockSize
		h.settleReply(h.write(c, off, fill(n*core.BlockSize, byte(i)), 0))
	}
}

// Overwrites on the small disk keep every store invariant, among them that no write fails with
// NoSpace while the cleaner has a victim, at each reserve, with and without clean_free, merging
// or not. Seed s runs configuration s%16 on workload s/16+1, so the first 1,600 seeds run 100
// workloads on each of the 16.
func TestOverwritesOnASmallDiskKeepTheCleanersInvariants(t *testing.T) {
	t.Parallel()
	seeds.Run(t, 0, 32, func(seed uint64) {
		cfg := cleanConfig()
		cfg.Log.Reserve = []uint32{1, 2, 4, 8}[seed%4]
		cfg.CleanFree = []int{-1, 4}[seed/4%2]
		h := newHarnessOn(t, cfg, cleanGeo)
		h.merging = seed/8%2 == 1
		smallOverwrites(h, seed/16+1)
	})
}

// Issue #125, seed 17859 of TestCleanerSurvivesCrashes: at a reserve of one segment, under the
// formula's, writes of new blocks fill the disk until a merge step's checkpoint, which the store
// begins at the end of an event after looking for a stall, finds no segment free for its first
// piece. No I/O is in flight to bring another event, so the store must fail that checkpoint in
// the same event, as it fails any item waiting for room it has no victim for, rather than keep
// it, and the piece's pool buffer, until a write comes. Once settled, nothing waits for room.
func TestASettledStoreLeavesNoCheckpointWaitingForRoom(t *testing.T) {
	t.Parallel()
	cfg := cleanConfig()
	cfg.Log.Reserve = 1
	h := primedWith(t, cfg)
	log := h.s.Log()
	full := false
	for i := range 400 {
		id := h.write(chunk(uint32(10+i/64)), uint32(i%64)*core.BlockSize, fill(core.BlockSize, byte(i)), 0)
		h.settle()
		full = full || errors.Is(h.reply(id).Err, disklog.ErrNoSpace)
		if log.Stalled() {
			t.Fatalf("write %d: the settled store has items waiting for room, a checkpoint's among them: %v", i, log.CheckpointStalled())
		}
	}
	if !full {
		t.Fatal("400 writes of new blocks never filled the disk")
	}
}
