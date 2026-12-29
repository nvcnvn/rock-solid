package chunkstore

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/loop/looptest"
	"github.com/nvcnvn/rock-solid/internal/lsm"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A write larger than one record goes to the log as several items of one version, the freeze in
// the first: on the 1 GiB test disk (64-block rounds) a whole chunk is 17 items, 16 of 62 blocks
// and one of 32. A 1-block W2 to the chunk right behind it merges against W1's pending block and
// is mapped and answered after W1.
func TestWriteOfSeveralItems(t *testing.T) {
	h := newHarness(t, testConfig())
	if n := h.s.Log().MaxWriteBlocks(); n != 62 {
		t.Fatalf("an item holds %d blocks", n)
	}
	rec := len(h.records)
	data := make([]byte, core.ChunkSize)
	core.NewRand(3).Fill(data)
	w1 := h.write(chunkC, 0, data, 1)
	w2 := h.write(chunkC, 5*core.BlockSize+7, []byte{0xee}, 1)
	h.settle()
	v1, v2 := h.ok(w1), h.ok(w2)
	if slices.Index(h.order, w2) < slices.Index(h.order, w1) || v2 != v1+1 {
		t.Fatalf("W2 at %#x answered before W1 at %#x", v2, v1)
	}
	var want []string
	want = append(want, "freeze v0x0 e1")
	for i := range 16 {
		want = append(want, fmt.Sprintf("write %d+62 v%#x", i*62, v1))
	}
	want = append(want, fmt.Sprintf("write 992+32 v%#x", v1), fmt.Sprintf("write 5+1 v%#x", v2))
	if got := h.logged(rec, chunkC); !slices.Equal(got, want) {
		t.Fatalf("logged %q", got)
	}
	data[5*core.BlockSize+7] = 0xee
	if got := h.readNow(chunkC, 0, core.ChunkSize); !bytes.Equal(got, data) {
		t.Fatalf("chunk differs at byte %d", firstDiff(got, data))
	}
}

// While a write of several items is partly durable, the replay point stays short of its first
// item's record, and a crash then leaves the durable items mapped under its version, so the next
// write's version continues past it.
func TestPartlyDurableWrite(t *testing.T) {
	h := newHarness(t, testConfig())
	h.oracle = sim.NewOracle[writtenRecord](0, newStoreModel())
	rec := len(h.records)
	w := h.write(chunkC, 0, fill(core.ChunkSize, 0x5a), 0)
	first := uint64(0)
	for {
		h.step()
		if first == 0 && len(h.records) > rec {
			first = h.records[rec].lsn
		}
		if first != 0 && h.s.Log().DurableLSN() >= first+2 {
			break
		}
	}
	if _, ok := h.replies[w]; ok {
		t.Fatal("answered before every item is durable")
	}
	if got := h.s.replayPoint(); got != first-1 {
		t.Fatalf("replay point %d with the first item at LSN %d", got, first)
	}
	durable := h.s.Log().DurableLSN()
	h.disk.Crash(func(int, core.LBA) bool { return false })
	h.recoverStore(disklog.ModeOpen)
	if h.s.Log().DurableLSN() != durable+1 {
		t.Fatalf("recovered to %d, durable %d and the start's first record", h.s.Log().DurableLSN(), durable)
	}
	ch, ok := h.s.Index().Chunk(testPool, chunkC)
	if !ok || ch.Version != 1<<32|1 {
		t.Fatalf("entry %+v after the crash", ch)
	}
	if got := h.readNow(chunkC, 0, core.BlockSize); !bytes.Equal(got, fill(core.BlockSize, 0x5a)) {
		t.Fatal("the durable items of the unacknowledged write are not mapped")
	}
	if got := h.readNow(chunkC, core.ChunkSize-core.BlockSize, core.BlockSize); !bytes.Equal(got, make([]byte, core.BlockSize)) {
		t.Fatal("an item that never became durable is mapped")
	}
	if v := h.sync(h.write(chunkC, 0, []byte{1}, 0)); v != 1<<32|2 {
		t.Fatalf("the next write took %#x", v)
	}
}

// smallDisk is a harness on a 16 MiB disk of 4-block segments.
func smallDisk(t *testing.T, cfg Config) *harness {
	pages := &looptest.Pages{}
	cfg.Pages = pages
	h := &harness{pages: pages, t: t, pool: sim.NewPool(16<<20, 0), disk: sim.NewDisk(4096), cfg: cfg,
		replies: map[uint64]Reply{}, seqOf: map[uint32]uint64{}, laneOf: map[uint32]uint8{}, steps: map[*lsm.Compaction]int{}, stepHeld: map[uint8]uint64{}, crashAt: -1, found: map[string]error{}, recSeq: map[core.LBA]uint64{}, cleanSeg: map[uint32]bool{}, recAt: map[uint64]int{}, newestIn: map[uint32]uint64{}, filled: map[uint32]float64{}}
	h.ctx = core.Context{Now: 1, Raw: 2, Pool: h.pool}
	geo, err := disklog.GeometryFor(16 << 20)
	if err != nil {
		t.Fatal(err)
	}
	if h.s, err = Format(&h.ctx, cfg, disklog.Superblock{LogID: 0x5eed, Geometry: geo}, &h.out); err != nil {
		t.Fatal(err)
	}
	h.s.cl.noVictim = h.noVictim
	h.take()
	h.settle()
	return h
}

// With only the reserve free and no segment the cleaner could free, the writes waiting for room fail
// with NoSpace to their callers in submit order, and later writes of their chunks may not carry
// their bytes.
func TestNoSpaceFailsInSubmitOrder(t *testing.T) {
	cfg := testConfig()
	cfg.Log.NoReserve, cfg.Log.Reserve = false, 1000
	h := smallDisk(t, cfg)
	var ids []uint64
	for i := range 60 {
		ids = append(ids, h.write(chunkC, uint32(i)*core.BlockSize+1, []byte{byte(i)}, 0))
	}
	h.settle()
	failedFrom := -1
	for i, id := range ids {
		err := h.reply(id).Err
		switch {
		case err == nil && failedFrom >= 0:
			t.Fatalf("write %d succeeded after write %d failed", i, failedFrom)
		case err != nil && !errors.Is(err, disklog.ErrNoSpace):
			t.Fatalf("write %d: %v", i, err)
		case err != nil && failedFrom < 0:
			failedFrom = i
		}
	}
	if failedFrom <= 0 {
		t.Fatalf("first failure at %d", failedFrom)
	}
	for _, id := range ids[:failedFrom] {
		h.ok(id)
	}
	if h.pool.Live() != h.liveBefore() {
		t.Fatalf("%d buffers outstanding", h.pool.Live()-h.liveBefore())
	}
}

// A checkpoint that fails keeps the index's frozen memtable for the next, and reads go on.
func TestCheckpointFailedKeepsFrozenMemtable(t *testing.T) {
	cfg := testConfig()
	h := smallDisk(t, cfg)
	for i := 0; ; i++ {
		id := h.write(chunkC, uint32(i%8)*core.BlockSize, fill(core.BlockSize, byte(i)), 0)
		h.settle()
		r := h.reply(id)
		if r.Err != nil {
			break
		}
	}
	tree := h.s.Index().Tree()
	runs := tree.Runs()
	before := h.s.FillView().Checkpoints.Count
	h.s.beginCheckpoint(&h.ctx, true, &h.out)
	h.s.pump(&h.ctx, &h.out)
	h.take()
	h.settle()
	if !tree.Frozen() || tree.Runs() != runs || h.s.checkpointing {
		t.Fatalf("after the failed checkpoint: frozen %v, %d runs (had %d)", tree.Frozen(), tree.Runs(), runs)
	}
	if f := h.s.FillView().Checkpoints; f != (FailedCheckpoints{before + 1, h.ctx.Now}) {
		t.Fatalf("the store counts %+v failed checkpoints at %d, want one more than %d", f, h.ctx.Now, before)
	}
	if got := h.readNow(chunkC, 0, 1); len(got) != 1 {
		t.Fatal("reads stopped")
	}
}

// The disk loses all its room at some step of a run of writes and checkpoints, the writes waiting
// are refused, and it has room again. Whatever the step, the store then takes writes and a checkpoint
// ends, also when one failed with twice max_replay_bytes of log after the manifest, past which writes
// wait for the next.
func TestAStoreWithRoomAgainTakesWrites(t *testing.T) {
	cfg := testConfig()
	cfg.Log.MaxReplayBytes = 8 * core.BlockSize
	behind := 0
	for k, idle := 0, false; !idle; k++ {
		h := smallDisk(t, cfg)
		for i := range 100 {
			h.write(chunkC, uint32(i)*core.BlockSize, fill(core.BlockSize, byte(i)), 0)
		}
		for range k {
			if idle = !h.step(); idle {
				break
			}
		}
		h.s.log.SetNoRoom(true)
		h.settle()
		if h.s.log.CheckpointDue() && h.s.log.ReplayBytes() >= 2*cfg.Log.MaxReplayBytes {
			behind++
		}
		manifest := h.s.log.Manifest().LSN
		h.s.log.SetNoRoom(false)
		for i := range 20 {
			id := h.write(chunkC, uint32(i)*core.BlockSize, fill(core.BlockSize, byte(i)), 0)
			h.settle()
			if err := h.reply(id).Err; err != nil {
				t.Fatalf("no room at step %d: write %d once there was room answered %v", k, i, err)
			}
		}
		if h.s.log.Manifest().LSN == manifest {
			t.Fatalf("no room at step %d: no checkpoint ended once there was room", k)
		}
	}
	if behind == 0 {
		t.Fatal("no checkpoint failed with twice max_replay_bytes after the manifest")
	}
	t.Logf("at %d steps the store was left behind", behind)
}

// Two writes overlap on a disk with no free segment and a checkpoint due. The first is durable, and the
// second, with a place for it in the open segment, waits for the pass that hears so to end, as a loop
// holds its log until then. The checkpoint fails for room, and the loop calls the store again and again
// in that pass, as it does while a replica on it replies. The store begins the checkpoint once, so the
// pass ends. The write is then answered done, whether a segment was freed before the pass ended or not,
// and once one is, a checkpoint ends without a restart.
func TestAWriteBesideACheckpointThatFailsForRoomIsAnswered(t *testing.T) {
	cfg := testConfig()
	cfg.Log.MaxReplayBytes = 8 * core.BlockSize
	waited := map[bool]int{}
	for n := range 16 {
		for full := range 8 {
			h := newHarnessOn(t, cfg, disklog.Geometry{SegmentBlocks: 16, SegmentCount: 1024})
			tries := 0
			h.s.cl.noVictim = func() {
				if tries++; tries > 1 {
					t.Fatalf("after %d writes: a checkpoint failed for room twice in one pass", n)
				}
			}
			write := func() uint64 {
				tries = 0
				return h.write(chunkC, 0, fill(core.BlockSize, byte(n)), 0)
			}
			call := func() {
				h.s.OnLog(&h.ctx, nil, &h.out)
				h.take()
			}
			release := func() {
				h.s.log.Release(&h.ctx, &h.s.lout)
				tries = 0
				call()
				for tries = 0; h.step(); tries = 0 {
				}
			}
			for range n {
				h.sync(write())
			}
			h.s.log.SetNoRoom(true)
			manifest := h.s.log.Manifest().LSN
			for i := range full + 1 {
				write()
				h.s.log.Hold()
				id, freed := write(), i == full
				tries = 0
				for tries == 0 && h.step() {
				}
				waits := tries > 0 && h.s.log.Queued() > 0
				for range 3 {
					call()
				}
				h.s.log.SetNoRoom(!freed)
				release()
				if waits {
					waited[freed]++
					h.ok(id)
				}
			}
			for range 10 {
				id := write()
				release()
				h.ok(id)
			}
			if h.s.log.Manifest().LSN == manifest {
				t.Fatalf("after %d writes: no checkpoint ended once there was room", n)
			}
		}
	}
	if waited[false] == 0 || waited[true] == 0 {
		t.Fatalf("checkpoints failed with a write waiting, by whether a segment was then freed: %v, want some of each", waited)
	}
	t.Logf("checkpoints failed with a write waiting, by whether a segment was then freed: %v", waited)
}

// Items in flight when the disk fails are never acknowledged: they report ErrInDoubt, queued ones
// the disk's error, and the store refuses writes until it is opened again.
func TestInDoubt(t *testing.T) {
	h := newHarness(t, testConfig())
	h.oracle = sim.NewOracle[writtenRecord](0, newStoreModel())
	h.disk.Inject(sim.Fault{Effect: sim.FailIO, When: sim.OnKind(core.ActDiskFsync)})
	a := h.write(chunkC, 0, []byte{1}, 0)
	b := h.write(chunkC, 1, []byte{2}, 0)
	h.settle()
	if err := h.reply(a).Err; !errors.Is(err, ErrInDoubt) {
		t.Fatalf("write in flight: %v", err)
	}
	if err := h.reply(b).Err; err == nil {
		t.Fatal("write queued behind a failed round succeeded")
	}
	if err := h.reply(h.write(chunkC, 2, []byte{3}, 0)).Err; !errors.Is(err, ErrUnavailable) {
		t.Fatalf("write after the disk failed: %v", err)
	}
	h.disk.ClearFaults()
	h.disk.Crash(func(int, core.LBA) bool { return false })
	h.recoverStore(disklog.ModeOpen)
	h.sync(h.write(chunkC, 2, []byte{3}, 0))
}

// A flush whose run check fails (lsm.ErrCheck) makes the store rebuild its index from the log:
// it refuses operations meanwhile, and the rebuilt index equals the byte-range oracle's.
func TestRunCheckRebuilds(t *testing.T) {
	cfg := testConfig()
	cfg.Log.MaxReplayBytes = 32 * core.BlockSize
	h := newHarness(t, cfg)
	r := core.NewRand(9)
	write := func(i int) {
		off := uint32(r.Below(16 * core.BlockSize))
		data := fill(1+int(r.Below(3*core.BlockSize)), byte(i))
		id := h.write(chunkC, off, data, uint64(i/10))
		h.settle()
		h.ok(id)
	}
	for i := range 30 {
		write(i)
	}
	h.s.plant.failCheck = true
	gen, refused, phases := h.s.logGen, 0, []string{h.s.Phase()}
	var ids []uint64
	for h.s.plant.failCheck || !h.s.Serving() {
		id := h.write(chunkC, 0, []byte{byte(len(ids))}, 3)
		ids = append(ids, id)
		if r, ok := h.replies[id]; ok && errors.Is(r.Err, ErrUnavailable) {
			refused++
		}
		h.step()
		if p := h.s.Phase(); p != phases[len(phases)-1] {
			phases = append(phases, p)
		}
	}
	h.settle()
	if refused == 0 || h.s.logGen != gen+1 {
		t.Fatalf("%d writes refused, %d restarts of the log", refused, h.s.logGen-gen)
	}
	if want := []string{"serving", "draining", "recovering", "replaying", "serving"}; !slices.Equal(phases, want) {
		t.Fatalf("store phases %v through the rebuild, want %v", phases, want)
	}
	for i := 40; i < 60; i++ {
		write(i)
	}
}

// A merge that fails its run check takes the same path: the store rebuilds its index from the
// log, the rebuilt index equals the byte-range oracle's, and write admission measures the new
// log afresh.
func TestMergeCheckRebuilds(t *testing.T) {
	cfg := testConfig()
	cfg.Log.MaxReplayBytes = 16 * core.BlockSize
	h := newHarness(t, cfg)
	var c *lsm.Compaction
	for i := 0; c == nil; i++ {
		if i > 500 {
			t.Fatal("no merge became due")
		}
		off := uint32(i%16) * core.BlockSize
		h.sync(h.write(chunkC, off, fill(7, byte(i)), 0))
		c = h.s.MergeDue()
	}
	c.Run()
	gen := h.s.logGen
	h.s.adm.measured, h.s.adm.rate, h.s.adm.tokens, h.s.adm.carry = true, 1, -5, -5
	h.s.plant.failMerge = true
	if err := h.s.InstallMerge(&h.ctx, c, &h.out); !errors.Is(err, lsm.ErrCheck) {
		t.Fatalf("install: %v", err)
	}
	h.take()
	h.settle()
	if !h.s.Serving() || h.s.logGen != gen+1 {
		t.Fatalf("serving %v after %d restarts of the log", h.s.Serving(), h.s.logGen-gen)
	}
	if a := h.s.adm; a.measured || a.rate != 0 || a.tokens != 0 || a.carry != 0 {
		t.Fatalf("the rebuilt store's bucket kept the old log's: measured %v, rate %v, tokens %v, carry %v", a.measured, a.rate, a.tokens, a.carry)
	}
}

// A checkpoint holding a chunk entry one byte short fails the open that loads it as a malformed
// run does, before replay reads the entry.
func TestAShortChunkEntryInACheckpointFailsTheOpen(t *testing.T) {
	cfg := testConfig()
	cfg.Log.MaxReplayBytes = 16 * core.BlockSize
	h := newHarness(t, cfg)
	h.inv.Off(invIndex)
	other := core.ChunkID{Volume: 1, Inode: 8, Index: 1}
	h.sync(h.write(other, 0, fill(7, 1), 0))
	key := appendChunkPrefix(nil, testPool, other)
	v, ok := h.s.Index().Tree().Get(key)
	if !ok {
		t.Fatal("the chunk has no entry")
	}
	if err := h.s.Index().Tree().Put(key, slices.Clone(v[:chunkValueSize-1])); err != nil {
		t.Fatal(err)
	}
	h.s.beginCheckpoint(&h.ctx, true, &h.out)
	h.s.pump(&h.ctx, &h.out)
	h.take()
	h.settle()
	flushed := h.s.Log().Manifest()
	for i := 0; h.s.Log().Manifest().Segment == flushed.Segment; i++ {
		if i == 500 {
			t.Fatalf("no manifest past segment %d after %d writes", flushed.Segment, i)
		}
		h.sync(h.write(chunkC, uint32(i%16)*core.BlockSize, fill(7, byte(i)), 0))
	}
	if h.reopen(disklog.ModeOpen) || !errors.Is(h.s.Err(), lsm.ErrMalformed) {
		t.Fatalf("serving %v, %v", h.s.Serving(), h.s.Err())
	}
}

// A run check that fails again after a rebuild, before any checkpoint completes, stops the store
// with the check's error instead of rebuilding without end.
func TestARunCheckFailingAfterARebuildStopsTheStore(t *testing.T) {
	cfg := testConfig()
	cfg.Log.MaxReplayBytes = 32 * core.BlockSize
	h := newHarness(t, cfg)
	h.s.plant.failChecks = true
	gen := h.s.logGen
	for i := 0; h.s.Err() == nil; i++ {
		if i == 5000 {
			t.Fatalf("no stop after %d steps and %d restarts of the log", i, h.s.logGen-gen)
		}
		if !h.step() {
			h.write(chunkC, uint32(i%16)*core.BlockSize, fill(core.BlockSize, byte(i)), 0)
		}
	}
	if !errors.Is(h.s.Err(), lsm.ErrCheck) || h.s.logGen != gen+1 {
		t.Fatalf("stopped with %v after %d restarts of the log", h.s.Err(), h.s.logGen-gen)
	}
}

// rebuild breaks the index as a run check failing first since a checkpoint does, runs the store
// until the index rebuilt from the log serves, and returns that index as the recovery left it,
// before the cleaner or a checkpoint changes it. Started on a settled store, the rebuild must
// give the index the store held. Settled after the rebuild, the store holds no pool buffer but
// its log's own.
func (h *harness) rebuild() [][2]string {
	h.t.Helper()
	x, err := h.tryRebuild()
	if err != nil {
		h.t.Fatal(err)
	}
	return x
}

// tryRebuild is rebuild, or why it did not end so, as with a planted bug.
func (h *harness) tryRebuild() ([][2]string, error) {
	gen := h.s.logGen
	if len(h.queue) == 0 && len(h.held) == 0 {
		h.expectIndex(invRebuild)
	}
	h.s.rebuilt = false
	h.s.indexBroken(&h.ctx, lsm.ErrCheck, &h.out)
	h.s.pump(&h.ctx, &h.out)
	h.take()
	for !h.s.Serving() && h.step() {
	}
	if !h.s.Serving() || h.s.logGen != gen+1 {
		return nil, fmt.Errorf("rebuild: serving %v after %d restarts of the log: %v", h.s.Serving(), h.s.logGen-gen, h.s.Err())
	}
	rebuilt := dumpIndex(h.s.Index())
	h.settle()
	if held := h.pool.Live() - h.abandoned; held != h.own {
		return nil, h.sliced(factsf(h.storeFacts(), "rebuild: once settled the store holds %d pool buffers, want its log's %d", held, h.own))
	}
	return rebuilt, nil
}

// A rebuild that starts while the cleaner reads the blocks it copies frees their buffers.
func TestARebuildFreesTheBlocksTheCleanerRead(t *testing.T) {
	h := newHarnessOn(t, cleanConfig(), cleanGeo)
	r := core.NewRand(1)
	reading := func() bool {
		return slices.ContainsFunc(h.s.cl.reads, func(rd cleanRead) bool { return rd.used && rd.piece >= 0 })
	}
	for i := 0; !reading(); i++ {
		if i == 50000 {
			t.Fatal("the cleaner read no block to copy")
		}
		if !h.step() {
			data := make([]byte, core.BlockSize)
			r.Fill(data)
			h.write(cleanChunks[r.Below(uint64(len(cleanChunks)))], uint32(r.Below(48))*core.BlockSize, data, 0)
		}
	}
	h.rebuild()
}

// cleanedHarness runs the cleaner workload on the small disk until the cleaner has freed a segment.
func cleanedHarness(t *testing.T) *harness {
	h := newHarnessOn(t, cleanConfig(), cleanGeo)
	r := core.NewRand(1)
	for i := 0; h.s.CleanStats().Freed == 0; i++ {
		if i == 20 {
			t.Fatal("the cleaner freed no segment")
		}
		cleanerWorkload(h, r, 100, nil)
	}
	return h
}

// failCheck fails a run check on path, a flush or a merge, and runs the store until the index
// rebuilt from the log serves, with writes going on.
func (h *harness) failCheck(path string) {
	h.t.Helper()
	gen := h.s.logGen
	r := core.NewRand(2)
	write := func() {
		data := make([]byte, core.BlockSize)
		r.Fill(data)
		h.write(cleanChunks[r.Below(uint64(len(cleanChunks)))], uint32(r.Below(48))*core.BlockSize, data, 0)
	}
	switch path {
	case "flush":
		h.s.plant.failCheck = true
		for i := 0; h.s.plant.failCheck || !h.s.Serving(); i++ {
			if i == 5000 || h.s.Err() != nil {
				h.t.Fatalf("no rebuild after %d steps: %v", i, h.s.Err())
			}
			write()
			h.step()
		}
	case "merge":
		c := h.s.MergeDue()
		for i := 0; c == nil; i++ {
			if i == 500 {
				h.t.Fatal("no merge became due")
			}
			write()
			h.settle()
			c = h.s.MergeDue()
		}
		c.Run()
		h.s.plant.failMerge = true
		if err := h.s.InstallMerge(&h.ctx, c, &h.out); !errors.Is(err, lsm.ErrCheck) {
			h.t.Fatalf("install: %v", err)
		}
		h.take()
	}
	h.settle()
	if !h.s.Serving() || h.s.logGen != gen+1 {
		h.t.Fatalf("serving %v after %d restarts of the log: %v", h.s.Serving(), h.s.logGen-gen, h.s.Err())
	}
}

// A run check that fails once the cleaner has freed segments, whose LSNs are gone for good,
// rebuilds the index from the runs the newest named manifest lists and the log after them, on the
// flush path and on the merge path, and the store serves again; its index then equals another
// rebuild's.
func TestRunCheckRebuildsAfterCleaning(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"flush", "merge"} {
		t.Run(path, func(t *testing.T) {
			h := cleanedHarness(t)
			h.failCheck(path)
			live := dumpIndex(h.s.Index())
			if again := h.rebuild(); !slices.Equal(again, live) {
				t.Fatalf("a second rebuild has %d entries, the live index %d", len(again), len(live))
			}
		})
	}
}

// firstPayloadLBA is the disk block holding the first byte of the blob at ref, and that byte's offset in it.
func firstPayloadLBA(t *testing.T, h *harness, ref disklog.BlobRef) (core.LBA, int) {
	t.Helper()
	sb := h.s.sb
	sh, err := disklog.DecodeSegmentHeader(h.disk.Read(sb.LBA(ref.Segment, 0), 1))
	if err != nil {
		t.Fatal(err)
	}
	left := sb.SegmentBlocks - ref.Block
	place := disklog.Place{LogID: sb.LogID, Seq: sh.Seq, Offset: ref.Block}
	rh, err := disklog.DecodeHeader(h.disk.Read(sb.LBA(ref.Segment, ref.Block), uint64(left)), place, left, nil)
	if err != nil {
		t.Fatal(err)
	}
	off := disklog.PayloadOffset(rh.Entries, int(ref.Entry))
	return sb.LBA(ref.Segment, ref.Block+rh.Layout.HeaderBlocks+uint32(off/core.BlockSize)), int(off % core.BlockSize)
}

// A rebuild that finds a run piece the manifest lists damaged on disk reports the log corrupt at
// the piece's record, rather than serving an index without the run.
func TestRebuildFromADamagedRunIsCorrupt(t *testing.T) {
	h := cleanedHarness(t)
	h.s.indexBroken(&h.ctx, lsm.ErrCheck, &h.out)
	h.s.pump(&h.ctx, &h.out)
	h.take()
	for len(h.s.loading) == 0 {
		if !h.step() {
			t.Fatalf("the rebuild loaded no run: %v", h.s.Err())
		}
	}
	var roots []disklog.BlobRef
	for root := range h.s.loading {
		roots = append(roots, root)
		lba, off := firstPayloadLBA(t, h, root)
		h.disk.FlipBit(lba, off, 0x01)
	}
	h.settle()
	var corrupt *disklog.CorruptError
	if h.s.Serving() || !errors.As(h.s.Err(), &corrupt) || !slices.ContainsFunc(roots, func(r disklog.BlobRef) bool { return r.LSN == corrupt.LSN }) {
		t.Fatalf("serving %v, error %v, want Corrupt at one of %v", h.s.Serving(), h.s.Err(), roots)
	}
}

// The store hands the log one run piece at a time, each once the one before is durable.
func TestOnePieceAtATime(t *testing.T) {
	cfg := testConfig()
	cfg.Log.MaxRecordBytes = 4 * core.BlockSize
	cfg.Log.MaxReplayBytes = 64 * core.BlockSize
	h := newHarness(t, cfg)
	r := core.NewRand(4)
	pieces := 0
	for range 400 {
		c := core.ChunkID{Index: uint32(r.Below(40))}
		h.write(c, uint32(r.Below(1000))*core.BlockSize+1, []byte{1}, 0)
		for h.step() {
			if h.s.piecesOut > 1 {
				t.Fatalf("%d pieces in flight", h.s.piecesOut)
			}
			if h.s.inPiece {
				pieces++
			}
		}
	}
	if h.s.Log().Manifest().IsNone() || h.s.Index().Tree().Runs() == 0 {
		t.Fatal("no checkpoint ran")
	}
	if pieces < 10 {
		t.Fatalf("%d steps with a piece in flight", pieces)
	}
}

// A store whose log a shard on the round driver writes to keeps serving when its log is out of
// room, failing the writes that wait, as one hosting no shard does: the round driver tells the
// shard of a round failed for room itself (#117).
func TestAStoreWithAShardOnTheRoundDriverServesOutOfRoom(t *testing.T) {
	cfg := cleanConfig()
	cfg.Log.Reserve, cfg.CleanFree = 4, -1
	h := newHarnessOn(t, cfg, cleanGeo)
	h.s.AddRemote(9, 1, 0, disklog.Replica{})
	var ids []uint64
	for i := 0; !slices.ContainsFunc(ids, func(id uint64) bool { return errors.Is(h.replies[id].Err, disklog.ErrNoSpace) }); i++ {
		if i == 5000 || h.s.Err() != nil {
			t.Fatalf("no write failed for room after %d steps, store error %v", i, h.s.Err())
		}
		if !h.step() {
			ids = append(ids, h.write(chunk(uint32(i)), 0, fill(16*core.BlockSize, byte(i)), 0))
		}
	}
	h.settle()
	if !h.s.Serving() {
		t.Fatalf("stopped with %v", h.s.Err())
	}
}

// inDoubtOverDiskSeeds runs body on harnesses whose disks differ only in their seed, so that a
// flush lands a failed write's blocks on some and reverts them on others.
func inDoubtOverDiskSeeds(t *testing.T, body func(t *testing.T, h *harness)) {
	geo, err := disklog.GeometryFor(diskBytes)
	if err != nil {
		t.Fatal(err)
	}
	for seed := range uint64(8) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			ds := sim.DefaultDiskSettings()
			ds.Seed = seed
			body(t, newHarnessOnDisk(t, testConfig(), geo, 0, ds))
		})
	}
}

// inDoubtWrite writes first whole and then second over its block 1 in a round whose write and
// linked flush both fail, so the disk has decided neither way on the round's blocks: reads see
// them until a flush lands or reverts them. It returns the second write's ID.
func inDoubtWrite(h *harness, first, second []byte) uint64 {
	h.sync(h.write(chunkC, 0, first, 0))
	h.disk.Inject(sim.Fault{Effect: sim.FailIO, When: sim.Once(sim.OnKind(core.ActDiskWrite))})
	h.disk.Inject(sim.Fault{Effect: sim.FailIO, When: sim.Once(sim.OnKind(core.ActDiskFsync))})
	return h.write(chunkC, core.BlockSize, second, 0)
}

// mapsWhatTheDiskKept fails unless the store's block 1 of chunkC reads, after a flush, as first's
// block 1 or as second.
func mapsWhatTheDiskKept(t *testing.T, h *harness, first, second []byte) {
	t.Helper()
	e, ok := h.s.Index().Lookup(testPool, chunkC, 1)
	if !ok {
		t.Fatal("block 1 is not mapped")
	}
	h.disk.Flush()
	if got := h.disk.Read(e.BlockLBA(1), 1); !bytes.Equal(got, first[core.BlockSize:]) && !bytes.Equal(got, second) {
		t.Fatalf("the index maps block 1 at %#x, a copy the disk lost, over the acknowledged first write", e.Version)
	}
}

// A serving store's write is left in doubt (#225), so the store stops; the node's process
// restarts on the same disk with no power loss, so the drive still shows the round's blocks. The
// recovery flushes first, so it maps block 1 to what the drive kept, never to a copy its next
// flush drops over the acknowledged first write.
func TestARestartAfterAWriteInDoubtMapsNoBlockTheDiskMayLose(t *testing.T) {
	inDoubtOverDiskSeeds(t, func(t *testing.T, h *harness) {
		first, second := fill(2*core.BlockSize, 1), fill(core.BlockSize, 2)
		w := inDoubtWrite(h, first, second)
		for h.s.Err() == nil && h.step() {
		}
		if r := h.reply(w); !errors.Is(r.Err, ErrInDoubt) || !errors.Is(h.s.Err(), ErrInDoubt) {
			t.Fatalf("the write whose round failed answered %+v, the store %v", r, h.s.Err())
		}
		h.disk.ClearFaults()
		h.queue, h.out = nil, Output{}
		h.abandoned, h.held = h.pool.Live(), nil
		closeStore(h.t, h.s, h.pages)
		h.s = newStore(h.cfg)
		if err := h.s.recover(&h.ctx, h.disk.Blocks(), disklog.ModeOpen); err != nil {
			t.Fatal(err)
		}
		h.s.pump(&h.ctx, &h.out)
		h.take()
		for !h.s.Serving() && h.s.Err() == nil && h.step() {
		}
		if !h.s.Serving() {
			t.Fatalf("the restart stopped: %v", h.s.Err())
		}
		mapsWhatTheDiskKept(t, h, first, second)
	})
}

// An index rebuild starts while a write's round is in flight, and the round is left in doubt
// (#114). The store keeps draining, then recovers its log in place with no restart: the recovery
// flushes first, so it maps block 1 to what the drive kept, and the store serves again.
func TestARebuildOverAWriteInDoubtMapsNoBlockTheDiskMayLose(t *testing.T) {
	inDoubtOverDiskSeeds(t, func(t *testing.T, h *harness) {
		first, second := fill(2*core.BlockSize, 1), fill(core.BlockSize, 2)
		w := inDoubtWrite(h, first, second)
		h.s.indexBroken(&h.ctx, lsm.ErrCheck, &h.out)
		h.s.pump(&h.ctx, &h.out)
		h.take()
		for !h.s.Serving() && h.s.Err() == nil && h.step() {
		}
		if r := h.reply(w); !errors.Is(r.Err, ErrInDoubt) || !h.s.Serving() {
			t.Fatalf("the write whose round failed answered %+v; the rebuilt store serves %v, stopped by %v", r, h.s.Serving(), h.s.Err())
		}
		mapsWhatTheDiskKept(t, h, first, second)
	})
}
