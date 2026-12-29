package chunkstore

import (
	"errors"
	"fmt"
	"math"
	"math/bits"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/loop/looptest"
	"github.com/nvcnvn/rock-solid/internal/lsm"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

const testPool core.PoolID = 1

// slabTree is a tree of cfg on the package's slab, which t closes at its end, failing if any page
// slab is still out after; under the seed flags t keeps no tree to its end.
func slabTree(t testing.TB, cfg lsm.Config) *lsm.Tree {
	t.Helper()
	pages := &looptest.Pages{}
	cfg.Pages = pages
	tree, err := lsm.New(TreeConfig(cfg))
	if err != nil {
		t.Fatal(err)
	}
	if !seeds.Default() {
		return tree
	}
	t.Cleanup(func() {
		tree.Close()
		if pages.Out != 0 {
			t.Errorf("%d bytes of page slabs out after the tree closed", pages.Out)
		}
	})
	return tree
}

// closeStore closes s, which pages served, and fails t if a page slab is still out.
func closeStore(t testing.TB, s *Store, pages *looptest.Pages) {
	t.Helper()
	s.Close()
	if pages.Out != 0 {
		t.Fatalf("%d bytes of page slabs out after the store closed", pages.Out)
	}
}

// harness runs a store over a simulated disk. Actions queue in the order the store emits them and
// run one at a time, oldest first, so operations pipeline behind the rounds in flight; replies
// are kept by request ID.
type harness struct {
	t       testing.TB
	pages   *looptest.Pages
	pool    *sim.Pool
	ctx     core.Context
	disk    *sim.Disk
	cfg     Config
	s       *Store
	out     Output
	queue   []core.Action
	bases   []BaseFetch
	replies map[uint64]Reply
	order   []uint64
	nextID  uint64
	calls   sim.Calls
	acts    []core.Action
	seqOf   map[uint32]uint64
	// slotData is each chunk slot's data as its newest write sent it, by the slot's first LBA.
	slotData map[core.LBA][]byte
	records  []writtenRecord
	oracle   *sim.Oracle[writtenRecord, *storeModel]
	// recovered is what the oracle expects of the last recovery.
	recovered *storeModel
	acked     uint64
	// executed counts the actions run since format; the step that would run action crashAt panics with errCrash instead.
	executed int
	crashAt  int
	// crashIf, when set, crashes as crashAt does before an oldest queued action it accepts;
	// failIf, when set, completes with Io action k, counting from 0, if it accepts it; and onStep,
	// when set, sees action k once the store has taken its completion; onWrite, when set, sees
	// a disk write of a serving store's segment in stream st before it runs, and onMerge each
	// merge step before it runs.
	crashIf func(a *core.Action) bool
	// replaying, when set, runs as a recovery starts, before the store settles into serving.
	replaying func()
	failIf    func(k int, a *core.Action) bool
	onStep    func(k int, a *core.Action)
	onWrite   func(a *core.Action, st disklog.Stream)
	onMerge   func(c *lsm.Compaction)
	// plant is the bug planted in every store a recovery starts.
	plant plants
	// changes is the chunk of each write and punch, by request ID.
	changes map[uint64]core.ChunkID
	// abandoned is the pool buffers left live by stores the harness dropped at a crash, and own
	// those a settled store holds for its log once formatted.
	abandoned, own int
	// merging runs the index's due merge steps after every action, as the disk's owner does;
	// steps counts each merge's installed steps, merges in the order they started.
	merging bool
	steps   map[*lsm.Compaction]int
	merges  []*lsm.Compaction
	// laneOf is each metadata segment's lane, and stepHeld the run bytes each merge worker's lane
	// wrote since the last manifest, which never pass one step and its partition and root, and,
	// under lane 0, the run and manifest piece bytes the checkpoint's lane wrote.
	laneOf      map[uint32]uint8
	stepHeld    map[uint8]uint64
	maxStepHeld uint64
	// stepBlocks counts the blocks of the records merge workers' lanes and manifests take, with the
	// segment headers they open.
	stepBlocks uint64
	// trims is every TRIM executed, timerAt the time the log's TRIM timer was last armed for, and
	// admitAt the store's AdmitTimer.
	trims            []core.Action
	timerAt, admitAt core.Tick
	// shuffle, when set, runs a queued action at random rather than the oldest, as an NVMe queue
	// may complete the commands it holds in any order but a flush.
	shuffle *core.Rand
	// maxCleanReads is the most reads a cleaner pass has had in flight, and maxMerging the most
	// merges begun and not finished at once.
	maxCleanReads, maxMerging int
	// held is the cleaner jobs taken from the store and not yet run: with late set, each runs
	// after a random number of later actions, as a worker may finish after the owner has taken
	// other events, and with hold set, only when a test runs it.
	held []*CleanJob
	late *core.Rand
	hold bool
	// timed moves the clock on by each disk action's simulated time as it completes, and light
	// keeps neither the actions, the records written nor the merges run, for runs that write a
	// disk many times.
	timed, light bool
	// ordered is the merged blocks of each gated write or punch as it was ordered, orderedIDs their
	// requests in the order the store ordered them, and logged its answer once its records were
	// durable or failed.
	ordered    map[uint64][]byte
	orderedIDs []uint64
	durableAt  map[uint64]Reply
	// wrote counts the blocks of every disk write run, and wroteIn those in each stream.
	wrote   uint64
	wroteIn [disklog.Meta + 1]uint64
	// recoveredLSN is the LSN the last recovery found, and loaded the manifest it loaded.
	recoveredLSN uint64
	loaded       disklog.ManifestPos
	// inv is the registry of the store's invariants, and catch has a broken one panic for
	// violated to return rather than fail the test.
	inv   sim.Invariants
	catch bool
	// bytes is the byte-range oracle of the acknowledged changes, nil in smallDisk's harness, and
	// sent each change not yet answered.
	bytes    *byteOracle
	sent     map[uint64]change
	maxEpoch uint64
	// checking is the chunks the current check compares with the oracle and views what it read of
	// them, dirty those acknowledged a change since the last check, seen their maps at it, touched
	// the LBA ranges written or trimmed since it, and full has the next check compare every chunk.
	checking []core.ChunkID
	touched  []lbaRange
	dirty    map[core.ChunkID]bool
	seen     map[core.ChunkID]*storeView
	views    map[core.ChunkID]*storeView
	full     bool
	// changed is set by a write or punch since the last recovery, unsettled by a crash with
	// actions queued.
	changed, unsettled bool
	// repliedLSN is the newest record that a write or punch answered OK since the last recovery
	// needs, and repliedID that request; unwritten lists the requests answered OK before a record
	// carried them, and since is the first record written since the last recovery.
	repliedLSN, repliedID uint64
	unwritten             []uint64
	since                 int
	// versionErr, recoverErr and found, by invariant, are the violations events found, for the
	// registry to report; indexBefore is the index the next recovery must finish with, under
	// invariant indexFor.
	versionErr, recoverErr error
	found                  map[string]error
	indexBefore            [][2]string
	indexFor               string
	// recSeq is the open sequence of the segment each record went to, by the record's header
	// LBA; cleanSeg marks the segments the cleaner's lane opened, and filled is the blocks the
	// cleaner's records took for each victim since its last free, by the victim's segment.
	recSeq   map[core.LBA]uint64
	cleanSeg map[uint32]bool
	filled   map[uint32]float64
	// recAt is the index in records of the newest record written at each LSN, and newestIn the
	// newest LSN of the records in each segment since it was last opened.
	recAt    map[uint64]int
	newestIn map[uint32]uint64
	// needs is what the manifest at NamedLSN namedAt needs in each segment, and floor its oldest
	// replay point; released is the segments the manifest named before it needed and it does not,
	// and windowReuses counts those opened again, written a chunk slot or trimmed before the
	// naming moves on.
	needs          map[uint32]string
	released       map[uint32]bool
	namedAt, floor uint64
	windowReuses   int
	// rw follows what each metadata victim's rewrites write; metaFreed counts the metadata victims
	// it charged once freed, and unrewritten the runs they held that no rewrite wrote again.
	rw                     rewrites
	metaFreed, unrewritten int
	// tape, once set, records the run for the steps a failure names.
	tape *storeTape
}

// advance moves the clock on by d, firing the log's TRIM timer if it falls due, and settles.
func (h *harness) advance(d core.Tick) {
	h.t.Helper()
	h.tick(d)
	h.settle()
}

// tick moves the clock on by d and fires the log's TRIM timer and the store's AdmitTimer if they
// fall due.
func (h *harness) tick(d core.Tick) {
	h.ctx.Now += d
	h.ctx.Raw += d
	if h.timerAt != 0 && h.timerAt <= h.ctx.Now {
		h.timerAt = 0
		h.s.OnEvent(&h.ctx, &core.Event{Kind: core.EvTimer, Timer: disklog.TrimTimer}, &h.out)
		h.take()
	}
	if h.admitAt != 0 && h.admitAt <= h.ctx.Now {
		h.admitAt = 0
		h.s.OnEvent(&h.ctx, &core.Event{Kind: core.EvTimer, Timer: AdmitTimer}, &h.out)
		h.take()
	}
}

var errCrash = errors.New("crash")

// writtenRecord is a record a round wrote: its segment and the open sequence it went under, its
// LSN, entries and each entry's payload, and whether a recovery found it lost.
type writtenRecord struct {
	segment  uint32
	seq      uint64
	lsn      uint64
	entries  []disklog.Entry
	payloads [][]byte
	lost     bool
}

func testConfig() Config {
	cfg := Config{Log: disklog.DefaultConfig(), Check: true}
	cfg.Log.MaxReplayBytes = 1 << 40
	cfg.Log.Check = true
	cfg.Log.NoReserve = true
	return cfg
}

func newHarness(t testing.TB, cfg Config) *harness {
	geo, err := disklog.GeometryFor(diskBytes)
	if err != nil {
		t.Fatal(err)
	}
	return newHarnessOn(t, cfg, geo)
}

// slotGeometry is a disk of 40 segments of 16 MiB, each holding 4 chunk slots.
var slotGeometry = disklog.Geometry{SegmentBlocks: 4096, SegmentCount: 40}

// slotSeedGeometry is a slot seed's disk: 512 segments of a chunk each, a slot segment holding one
// slot, as on the smallest disks with slots.
var slotSeedGeometry = disklog.Geometry{SegmentBlocks: core.BlocksPerChunk, SegmentCount: 512}

// slotSeed reports whether a seeded store run that gives one seed in every a disk with chunk slots
// and whole-chunk writes gives seed one.
func slotSeed(seed, every uint64) bool { return seed%every == 2 }

// slotStats counts a seeded run's slot seeds: those run, those that wrote a chunk slot, those in
// which replay applied or held a slot write, and those whose cleaner freed a segment while a slot
// was in use.
type slotStats struct{ seeds, wrote, replayed, cleaned int }

// add counts a slot seed by what it reached.
func (s *slotStats) add(wrote, replayed, cleaned bool) {
	s.seeds++
	if wrote {
		s.wrote++
	}
	if replayed {
		s.replayed++
	}
	if cleaned {
		s.cleaned++
	}
}

// check logs the counts and fails t if the run's slot seeds, more than one, wrote no slot: one seed
// replayed alone may write none.
func (s *slotStats) check(t *testing.T) {
	t.Helper()
	t.Logf("slot seeds: %d run, %d wrote a slot, %d replayed or held one, %d cleaned with one in use", s.seeds, s.wrote, s.replayed, s.cleaned)
	if s.seeds > 1 && s.wrote == 0 {
		t.Fatalf("none of %d slot seeds wrote a chunk slot", s.seeds)
	}
}

// slotReplayed reports whether the last recovery replayed a slot write's record, one past the
// manifest it loaded.
func (h *harness) slotReplayed() bool {
	return slices.ContainsFunc(h.records, func(r writtenRecord) bool {
		return !r.lost && r.lsn > h.loaded.LSN && r.lsn <= h.recoveredLSN && slices.ContainsFunc(r.entries, func(e disklog.Entry) bool { return e.Kind == disklog.EntrySlot })
	})
}

// newHarnessOn is newHarness on a disk cut as geo.
func newHarnessOn(t testing.TB, cfg Config, geo disklog.Geometry) *harness {
	return newHarnessReserving(t, cfg, geo, 0)
}

// newHarnessReserving is newHarnessOn with a pool reserve of reserve bytes past its 32 MiB.
func newHarnessReserving(t testing.TB, cfg Config, geo disklog.Geometry, reserve int) *harness {
	return newHarnessOnDisk(t, cfg, geo, reserve, sim.DefaultDiskSettings())
}

// newHarnessOnDisk is newHarnessReserving on a disk of settings ds, whose seed decides which of
// a failed write's blocks a flush lands.
func newHarnessOnDisk(t testing.TB, cfg Config, geo disklog.Geometry, reserve int, ds sim.DiskSettings) *harness {
	pool := sim.NewPool(32<<20+reserve, 0)
	pool.Reserve(reserve)
	return newHarnessWithPool(t, cfg, geo, pool, ds)
}

// newHarnessWithPool is newHarnessOnDisk with pool as its buffers.
func newHarnessWithPool(t testing.TB, cfg Config, geo disklog.Geometry, pool *sim.Pool, ds sim.DiskSettings) *harness {
	pages := &looptest.Pages{}
	cfg.Pages = pages
	h := &harness{pages: pages, t: t, pool: pool, disk: sim.NewDiskWith(geo.DiskBlocks(), ds), cfg: cfg,
		replies: map[uint64]Reply{}, seqOf: map[uint32]uint64{}, steps: map[*lsm.Compaction]int{}, laneOf: map[uint32]uint8{}, stepHeld: map[uint8]uint64{}, slotData: map[core.LBA][]byte{}, crashAt: -1,
		bytes: newByteOracle(), sent: map[uint64]change{}, found: map[string]error{}, recSeq: map[core.LBA]uint64{}, cleanSeg: map[uint32]bool{}, recAt: map[uint64]int{}, newestIn: map[uint32]uint64{}, filled: map[uint32]float64{}, dirty: map[core.ChunkID]bool{}, seen: map[core.ChunkID]*storeView{}, views: map[core.ChunkID]*storeView{}}
	h.register()
	h.ctx = core.Context{Now: 1, Raw: 2, Pool: h.pool}
	var err error
	if h.s, err = Format(&h.ctx, cfg, disklog.Superblock{LogID: 0x5eed, Geometry: geo}, &h.out); err != nil {
		t.Fatal(err)
	}
	h.s.metaVictim, h.s.cl.noVictim = h.noteMetaVictim, h.noVictim
	h.take()
	h.settle()
	h.executed, h.own, h.trims = 0, h.pool.Live(), nil
	return h
}

// take moves the store's actions to the queue and its replies to the reply book.
func (h *harness) take() {
	h.queue, h.bases = append(h.queue, h.out.Actions...), append(h.bases, h.out.Bases...)
	if !h.light {
		h.acts = append(h.acts, h.out.Actions...)
	}
	for _, r := range h.out.Replies {
		if _, dup := h.replies[r.ID]; dup {
			h.t.Fatalf("request %d answered twice", r.ID)
		}
		h.replies[r.ID] = r
		h.calls.Answer(r.ID)
		h.order = append(h.order, r.ID)
		if _, ok := h.changes[r.ID]; ok && r.Err == nil && r.Version != 0 && !h.light {
			if !h.replied(r.ID) {
				h.unwritten = append(h.unwritten, r.ID)
			}
		}
		if ch, ok := h.sent[r.ID]; ok {
			delete(h.sent, r.ID)
			switch {
			case h.bytes == nil:
			case ch.drop:
				if _, kept := h.s.ix.Chunk(testPool, ch.c); r.Err == nil && !kept {
					delete(h.bytes.chunks, ch.c)
					h.dirty[ch.c] = true
				}
			case r.Err == nil:
				h.ackChange(ch, r.Version)
			case r.Version != 0 && !errors.Is(r.Err, ErrDropped):
				h.ackTorn(ch, r.Version)
			}
		}
	}
	for _, r := range h.out.Ordered {
		if h.ordered == nil {
			h.ordered, h.durableAt = map[uint64][]byte{}, map[uint64]Reply{}
		}
		h.ordered[r.ID] = []byte{}
		h.orderedIDs = append(h.orderedIDs, r.ID)
		if r.Buf != core.NoBuf {
			h.ordered[r.ID] = slices.Clone(h.pool.Bytes(r.Buf))
			h.pool.Free(r.Buf)
		}
	}
	for _, r := range h.out.Logged {
		if h.durableAt == nil {
			h.ordered, h.durableAt = map[uint64][]byte{}, map[uint64]Reply{}
		}
		h.durableAt[r.ID] = r
	}
	var asks []raftshard.Mail
	for _, m := range h.out.Mail {
		if m.Kind == raftshard.MailFlush || m.Kind == raftshard.MailPiece {
			asks = append(asks, m)
		}
	}
	h.out.Reset()
	for _, m := range asks {
		h.s.RemotePiece(m.Owner, m.Base, nil, false)
		h.s.OnLog(&h.ctx, nil, &h.out)
		h.take()
	}
}

// step runs the oldest queued action and hands its completion to the store.
func (h *harness) step() bool {
	if len(h.queue) == 0 && h.s.rec != nil && h.timerAt != 0 {
		// Recovery waits to read a block that failed again.
		h.ctx.Now, h.ctx.Raw, h.timerAt = max(h.ctx.Now, h.timerAt), max(h.ctx.Raw, h.timerAt), 0
		h.s.OnEvent(&h.ctx, &core.Event{Kind: core.EvTimer, Timer: disklog.TrimTimer}, &h.out)
		h.take()
		return true
	}
	if len(h.queue) == 0 {
		if h.hold || len(h.held) == 0 {
			return false
		}
		h.runClean(0)
		return true
	}
	if h.executed == h.crashAt || h.crashIf != nil && h.crashIf(&h.queue[0]) {
		panic(errCrash)
	}
	h.executed++
	a := h.queue[0]
	if h.shuffle != nil {
		a = h.unordered()
	} else {
		h.queue = h.queue[1:]
	}
	if a.Kind == core.ActSetTimer && a.Timer == AdmitTimer {
		h.admitAt = a.At
		return true
	}
	if a.Kind == core.ActSetTimer {
		h.timerAt = a.At
		return true
	}
	if a.Kind == core.ActDiskTrim {
		h.trims = append(h.trims, a)
		if !h.light {
			for s := uint32(uint64(a.LBA) / uint64(h.s.sb.SegmentBlocks)); uint64(s)*uint64(h.s.sb.SegmentBlocks) < uint64(a.LBA)+a.Len/core.BlockSize; s++ {
				h.reused(s, "trimmed")
			}
		}
	}
	if a.Kind == core.ActDiskTrim || a.Kind == core.ActDiskWrite {
		h.touch(a.LBA, a.LBA+core.LBA(a.Len/core.BlockSize))
	}
	if a.Kind == core.ActDiskWrite {
		h.wrote += a.Len / core.BlockSize
		if h.s.Serving() {
			_, st := h.s.Log().Usage(uint32(uint64(a.LBA) / uint64(h.s.sb.SegmentBlocks)))
			h.wroteIn[st] += a.Len / core.BlockSize
			if h.onWrite != nil {
				h.onWrite(&a, st)
			}
		}
		if !h.light {
			h.noteWrite(&a)
		}
	}
	if h.failIf != nil && h.failIf(h.executed-1, &a) {
		io := a.IO
		h.disk.Inject(sim.Fault{Effect: sim.FailIO, When: sim.Once(func(op sim.DiskOp, _ *core.Rand) bool { return op.IO == io })})
	}
	ev, took := h.disk.ExecuteTimed(h.pool, &a)
	if h.timed {
		h.tick(took)
	}
	recovering := !h.s.Serving()
	h.s.OnEvent(&h.ctx, &ev, &h.out)
	if recovering && h.s.Serving() {
		h.recoveryDone()
	}
	h.take()
	h.noteDurable()
	h.noteCleanReads()
	for c := h.mergeDue(); c != nil; c = h.mergeDue() {
		if h.onMerge != nil {
			h.onMerge(c)
		}
		c.Run()
		if err := h.s.InstallMerge(&h.ctx, c, &h.out); err != nil {
			h.t.Fatal(err)
		}
		if h.light {
			h.take()
			continue
		}
		h.noteMerge(c)
		if h.steps[c] == 0 {
			h.merges = append(h.merges, c)
		}
		h.steps[c]++
		running := 0
		for _, m := range h.merges[max(0, len(h.merges)-8):] {
			if !m.Finished() {
				running++
			}
		}
		h.maxMerging = max(h.maxMerging, running)
		h.take()
	}
	for j := h.s.CleanDue(); j != nil; j = h.s.CleanDue() {
		h.held = append(h.held, j)
	}
	for i := 0; i < len(h.held) && !h.hold; {
		if h.late != nil && h.late.Below(4) != 0 {
			i++
			continue
		}
		h.runClean(i)
	}
	if h.onStep != nil {
		h.onStep(h.executed-1, &a)
	}
	h.noteStore()
	return true
}

// runClean runs the held cleaner job i, as its worker does, and hands it back to the store.
func (h *harness) runClean(i int) {
	j := h.held[i]
	h.held = slices.Delete(h.held, i, i+1)
	j.Run(h.pool)
	h.s.InstallClean(&h.ctx, j, &h.out)
	h.take()
}

// unordered takes a queued action at random, except that a flush completes after the writes
// queued before it, as a driver's flush command does.
func (h *harness) unordered() core.Action {
	k := int(h.shuffle.Below(uint64(len(h.queue))))
	if h.queue[k].Kind == core.ActDiskFsync && slices.ContainsFunc(h.queue[:k], func(a core.Action) bool { return a.Kind == core.ActDiskWrite }) {
		k = 0
	}
	a := h.queue[k]
	h.queue = slices.Delete(h.queue, k, k+1)
	return a
}

// noteCleanReads fails when a cleaner pass has more reads in flight than the cleaner's read
// depth, and keeps the most it has seen.
func (h *harness) noteCleanReads() {
	for _, p := range h.s.cl.passes {
		if p.job.reads > cleanReadDepth {
			h.t.Fatalf("a cleaner pass has %d reads in flight, above its depth of %d", p.job.reads, cleanReadDepth)
		}
		h.maxCleanReads = max(h.maxCleanReads, p.job.reads)
	}
}

func (h *harness) mergeDue() *lsm.Compaction {
	if !h.merging {
		return nil
	}
	return h.s.MergeDue()
}

// noteSteps adds the run pieces a record on a merge worker's lane holds to that worker's step,
// and the run and manifest pieces on the checkpoint's lane, lane 0, to the checkpoint's share,
// and starts every share again at a manifest. A worker holding more than a step beyond the
// manifests, or a checkpoint more than twice max_replay_bytes and a step, which is what the
// reserve holds for each, breaks invHeld.
func (h *harness) noteSteps(segment uint32, entries []disklog.Entry) {
	lane, ok := h.laneOf[segment]
	piece := h.s.Log().MaxBlobBytes()
	step := max(h.cfg.Log.CompactionStepBytes, piece) + 2*piece
	for _, e := range entries {
		switch {
		case e.Kind != disklog.EntryBlob || !ok:
		case e.BlobKind == disklog.BlobManifest:
			clear(h.stepHeld)
		case lane == 0 && (e.BlobKind == disklog.BlobRun || e.BlobKind == disklog.BlobManifestPiece):
			h.stepHeld[0] += e.Length
			if most := 2*h.cfg.Log.MaxReplayBytes + step; h.stepHeld[0] > most {
				h.violate(invHeld, fmt.Errorf("the checkpoint wrote %d bytes of runs and manifest pieces since the last manifest, above its share of %d", h.stepHeld[0], most))
			}
		case e.BlobKind == disklog.BlobRun:
			h.stepHeld[lane] += e.Length
			h.maxStepHeld = max(h.maxStepHeld, h.stepHeld[lane])
			if h.stepHeld[lane] > step {
				h.violate(invHeld, fmt.Errorf("merge worker %d wrote %d bytes of runs since the last manifest, above a step's %d", lane, h.stepHeld[lane], step))
			}
		}
	}
}

// settleSteps bounds a settle, so that a store that never goes quiet fails rather than runs away.
const settleSteps = 100_000

func (h *harness) settle() {
	for n := 0; h.step(); n++ {
		if n == settleSteps {
			h.t.Fatalf("the store did not settle within %d actions: %+v", settleSteps, h.s.CleanStats())
		}
	}
	h.check(false)
}

// recoveryDone takes a finished recovery to the crash oracle, which the byte-range oracle then
// follows, and compares its index with the one expected of it.
func (h *harness) recoveryDone() {
	h.headersOnDisk()
	h.recoveredNewest()
	h.rw = rewrites{}
	clear(h.stepHeld)
	clear(h.filled)
	h.recoveredIndex()
	h.repliesSurvive()
	h.changed, h.full = false, true
	if h.oracle == nil {
		if h.unsettled {
			h.t.Fatal("a crash with actions queued needs the crash oracle to know which changes in flight recovery keeps")
		}
		return
	}
	m, err := h.oracle.Recovered(h.s.Log().DurableLSN())
	if err != nil {
		h.recoverErr = err
		return
	}
	h.recovered, h.acked = m, h.s.Log().DurableLSN()
	h.recoveredLSN, h.loaded = h.acked, h.s.Log().Manifest()
	if h.bytes != nil {
		h.bytes.rebase(m)
	}
}

// usageErr checks that every segment outside the metadata stream counts as many live blocks
// as the index's records in it refer to, and the index as many slot-held ones as its slots' counts.
func (h *harness) usageErr() error {
	if !h.s.Serving() {
		return nil
	}
	geo := h.s.sb.Geometry
	want := make([]uint32, geo.SegmentCount)
	h.s.Index().SegmentLive(geo.SegmentBlocks, want)
	held := make([]uint32, geo.SegmentCount)
	h.s.Index().SegmentSlotHeld(held)
	for s := uint32(1); s < geo.SegmentCount; s++ {
		u, stream := h.s.Log().Usage(s)
		// A slot segment keeps the stream of its last use as a log segment; it has none of its own.
		if (stream == disklog.Meta && u.State != disklog.SegmentSlot || u.State == disklog.SegmentFree) && want[s] != 0 {
			return fmt.Errorf("segment %d is free or metadata, and the index's records in it refer to %d blocks", s, want[s])
		}
		if stream != disklog.Meta && u.State == disklog.SegmentUsed && u.Live != want[s] {
			return fmt.Errorf("segment %d counts %d live blocks, the index's records in it %d", s, u.Live, want[s])
		}
		if got := h.s.Index().SlotHeld(s); got != held[s] || got > want[s] {
			return fmt.Errorf("segment %d holds %d slot blocks' headers, the slots' counts %d, of %d live", s, got, held[s], want[s])
		}
	}
	return nil
}

// poolsErr checks that the live blocks the index keeps by pool are those its maps refer to, and
// sum to what the segments outside the metadata stream count, and that the disk's fill counts
// those and the metadata segments', with each slot segment's free slots and spare blocks added.
func (h *harness) poolsErr() error {
	if !h.s.Serving() {
		return nil
	}
	kept, counted := h.s.Index().PoolsLive(nil), h.s.Index().CountPools(nil)
	if !slices.Equal(kept, counted) {
		return fmt.Errorf("the index keeps pools' live blocks %v, its maps refer to %v", kept, counted)
	}
	var pools, segments, meta, slots uint64
	for _, p := range kept {
		pools += p.Live
	}
	for s := uint32(1); s < h.s.sb.SegmentCount; s++ {
		switch u, stream := h.s.Log().Usage(s); {
		case u.State == disklog.SegmentSlot:
			slots += uint64(h.s.sb.SegmentBlocks) - uint64(bits.OnesCount32(u.Live))*core.BlocksPerChunk
		case stream == disklog.Meta:
			meta += uint64(u.Live)
		default:
			segments += uint64(u.Live)
		}
	}
	if pools != segments {
		return fmt.Errorf("the pools hold %d live blocks, the chunk segments count %d", pools, segments)
	}
	if fill := h.s.Log().LiveBlocks(); fill != segments+meta+slots {
		return fmt.Errorf("the disk's fill is %d live blocks, its chunk, metadata and slot segments count %d", fill, segments+meta+slots)
	}
	return nil
}

func (h *harness) noteDurable() {
	if h.oracle == nil || h.s.Log() == nil || h.s.Log().DurableLSN() <= h.acked {
		return
	}
	h.acked = h.s.Log().DurableLSN()
	if err := h.oracle.Acked(h.acked); err != nil {
		h.t.Fatal(err)
	}
}

// noteWrite decodes the record a round writes, taking each segment's open sequence from the
// write that opened it.
func (h *harness) noteWrite(a *core.Action) {
	var img []byte
	for _, v := range a.Vec {
		img = append(img, h.pool.Bytes(v.Buf)[:v.Len]...)
	}
	geo := h.s.sb.Geometry
	if h.s.sb.LogID == 0 || len(img) < core.BlockSize {
		return
	}
	if a.Len == core.ChunkSize {
		h.reused(uint32(uint64(a.LBA)/uint64(geo.SegmentBlocks)), "written a chunk slot")
		if h.oracle != nil {
			h.slotData[a.LBA] = img
		}
		return
	}
	lba := a.LBA
	segment := uint32(uint64(lba) / uint64(geo.SegmentBlocks))
	if sh, err := disklog.DecodeSegmentHeader(img); err == nil && sh.LogID == h.s.sb.LogID {
		h.reused(segment, "opened again")
		h.opened(segment)
		h.rewriteOpened(segment)
		h.seqOf[segment] = sh.Seq
		h.cleanSeg[segment] = sh.Stream == disklog.Cold && sh.Lane == 1
		if sh.Stream == disklog.Meta {
			h.laneOf[segment] = sh.Lane
		} else {
			delete(h.laneOf, segment)
		}
		img, lba = img[core.BlockSize:], lba+1
	}
	h.recSeq[lba] = h.seqOf[segment]
	place := disklog.Place{LogID: h.s.sb.LogID, Seq: h.seqOf[segment], Offset: uint32(uint64(lba) % uint64(geo.SegmentBlocks))}
	d, err := disklog.DecodeRecord(img, place, math.MaxUint32, nil)
	if err != nil {
		return
	}
	if lane, ok := h.laneOf[segment]; ok && (lane > 0 || slices.ContainsFunc(d.Entries, func(e disklog.Entry) bool {
		return e.Kind == disklog.EntryBlob && (e.BlobKind == disklog.BlobManifest || e.BlobKind == disklog.BlobManifestPiece)
	})) {
		h.stepBlocks += a.Len / core.BlockSize
	}
	if lane, ok := h.laneOf[segment]; ok {
		h.noteRewrite(lane, a, d.Entries)
	}
	if h.cleanSeg[segment] {
		h.noteFilled(a.Len/core.BlockSize, d.Entries)
	}
	h.newestIn[segment] = max(h.newestIn[segment], d.Record.LSN)
	h.recAt[d.Record.LSN] = len(h.records)
	rec := writtenRecord{segment: segment, seq: h.seqOf[segment], lsn: d.Record.LSN, entries: slices.Clone(d.Entries)}
	for i, e := range d.Entries {
		p := slices.Clone(d.Payload(i))
		if e.Kind == disklog.EntrySlot {
			p = h.slotData[geo.SlotLBA(e.Segment, e.Slot)]
		}
		rec.payloads = append(rec.payloads, p)
	}
	h.records = append(h.records, rec)
	h.noteSteps(segment, d.Entries)
	if h.oracle != nil {
		// A start's own first record says where its recovery ended, also if a crash leaves the start unfinished.
		if len(rec.entries) == 0 {
			if _, err := h.oracle.Recovered(rec.lsn - 1); err != nil {
				h.recoverErr = err
				return
			}
		}
		if err := h.oracle.Written(rec.lsn, rec); err != nil {
			h.t.Fatal(err)
		}
	}
}

// replied raises repliedLSN to the newest record written since the last recovery that carries a
// write, punch or slot of the change id was answered OK at, and reports whether there is one.
func (h *harness) replied(id uint64) bool {
	c, v := h.changes[id], h.replies[id].Version
	for i := len(h.records) - 1; i >= h.since; i-- {
		if slices.ContainsFunc(h.records[i].entries, func(e disklog.Entry) bool {
			return e.Chunk == c && e.Version == v && (e.Kind == disklog.EntryWrite || e.Kind == disklog.EntryPunch || e.Kind == disklog.EntrySlot)
		}) {
			if lsn := h.records[i].lsn; lsn > h.repliedLSN {
				h.repliedLSN, h.repliedID = lsn, id
			}
			return true
		}
	}
	return false
}

// repliesSurvive breaks invAcked unless every write and punch answered OK since the last recovery
// has its records at or below the LSN the recovery found.
func (h *harness) repliesSurvive() {
	lsn := h.s.Log().DurableLSN()
	for _, id := range h.unwritten {
		if !h.replied(id) && h.recoverErr == nil {
			h.recoverErr = fmt.Errorf("request %d was answered OK, and no record written carries it", id)
		}
	}
	if h.repliedLSN > lsn && h.recoverErr == nil {
		h.recoverErr = fmt.Errorf("request %d was answered OK with its record at LSN %d, and recovery found LSN %d", h.repliedID, h.repliedLSN, lsn)
	}
	h.repliedLSN, h.unwritten, h.since = 0, h.unwritten[:0], len(h.records)
}

func (h *harness) id() uint64 {
	h.nextID++
	h.calls.Open(h.nextID, "request", h.ctx.Now)
	return h.nextID
}

// change is a new request ID for a write or punch of chunk c.
func (h *harness) change(c core.ChunkID) uint64 {
	if h.changes == nil {
		h.changes = map[uint64]core.ChunkID{}
	}
	id := h.id()
	h.changes[id] = c
	h.changed = true
	return id
}

// send keeps change ch, request id, for the byte-range oracle to apply once it is acknowledged.
func (h *harness) send(id uint64, ch change) {
	h.maxEpoch = max(h.maxEpoch, ch.epoch)
	if h.bytes != nil && !h.light {
		ch.data = slices.Clone(ch.data)
		h.sent[id] = ch
	}
}

// writeBuf lays data out at off in a buffer of the blocks it touches, the rest poisoned.
func (h *harness) writeBuf(off uint32, data []byte) core.IOBuf {
	first, last := spanOf(off, uint32(len(data)))
	buf, err := h.pool.Alloc((int(last) - int(first) + 1) * core.BlockSize)
	if err != nil {
		h.t.Fatal(err)
	}
	copy(h.pool.Bytes(buf)[off%core.BlockSize:], data)
	return buf
}

func (h *harness) write(c core.ChunkID, off uint32, data []byte, epoch uint64) uint64 {
	return h.writeReq(c, off, data, Request{Pool: testPool, Epoch: epoch})
}

func (h *harness) writeExpect(c core.ChunkID, off uint32, data []byte, ver uint64) uint64 {
	return h.writeReq(c, off, data, Request{Pool: testPool, HasVer: true, Ver: ver})
}

// writeReq writes data at off of chunk c with r's other fields.
func (h *harness) writeReq(c core.ChunkID, off uint32, data []byte, r Request) uint64 {
	r.ID, r.Pool, r.Chunk, r.Off, r.Len, r.Buf = h.change(c), testPool, c, off, uint32(len(data)), h.writeBuf(off, data)
	h.send(r.ID, change{c: c, off: off, n: r.Len, data: data, epoch: r.Epoch})
	h.s.Write(&h.ctx, r, &h.out)
	h.take()
	return r.ID
}

func (h *harness) punch(c core.ChunkID, off, n uint32, epoch uint64) uint64 {
	id := h.change(c)
	h.send(id, change{c: c, off: off, n: n, epoch: epoch})
	h.s.Punch(&h.ctx, Request{Pool: testPool, ID: id, Chunk: c, Off: off, Len: n, Epoch: epoch}, &h.out)
	h.take()
	return id
}

// drop drops chunk c for a give-up of its PG's intervals up to interval.
func (h *harness) drop(c core.ChunkID, interval uint32) uint64 {
	id := h.id()
	h.send(id, change{c: c, drop: true})
	h.s.Revert(&h.ctx, id, testPool, c, interval, &h.out)
	h.take()
	return id
}

func (h *harness) read(c core.ChunkID, off, n uint32) uint64 {
	id := h.id()
	h.s.Read(&h.ctx, Request{Pool: testPool, ID: id, Chunk: c, Off: off, Len: n}, &h.out)
	h.take()
	return id
}

func (h *harness) readAt(c core.ChunkID, off, n uint32, ver uint64) uint64 {
	id := h.id()
	h.s.Read(&h.ctx, Request{Pool: testPool, ID: id, Chunk: c, Off: off, Len: n, HasVer: true, Ver: ver}, &h.out)
	h.take()
	return id
}

// reply returns the reply to id, which must have come.
func (h *harness) reply(id uint64) Reply {
	h.t.Helper()
	r, ok := h.replies[id]
	if !ok {
		h.t.Fatalf("request %d not answered", id)
	}
	return r
}

// sync settles, then returns the version request id got.
func (h *harness) sync(id uint64) uint64 {
	h.t.Helper()
	h.settle()
	return h.ok(id)
}

func (h *harness) ok(id uint64) uint64 {
	h.t.Helper()
	r := h.reply(id)
	if r.Err != nil {
		h.t.Fatalf("request %d: %v", id, r.Err)
	}
	return r.Version
}

// bytesOf returns a read reply's bytes and frees its buffer.
func (h *harness) bytesOf(id uint64, off, n uint32) []byte {
	h.t.Helper()
	r := h.reply(id)
	if r.Err != nil {
		h.t.Fatalf("read %d: %v", id, r.Err)
	}
	b := slices.Clone(h.pool.Bytes(r.Buf)[off%core.BlockSize:][:n])
	h.pool.Free(r.Buf)
	return b
}

// readNow reads through the store and returns the bytes.
func (h *harness) readNow(c core.ChunkID, off, n uint32) []byte {
	h.t.Helper()
	id := h.read(c, off, n)
	h.settle()
	return h.bytesOf(id, off, n)
}

// block reads block b of the chunk from the index and the disk, as the snapshot of epoch reads it
// when epoch is not 0.
func (h *harness) block(c core.ChunkID, b uint16, epoch uint64) []byte {
	ix := h.s.Index()
	e, ok := ix.Lookup(testPool, c, b)
	if epoch != 0 {
		e, ok = ix.LookupAt(testPool, c, b, epoch)
	}
	if !ok || e.LBA == 0 {
		return make([]byte, core.BlockSize)
	}
	return h.disk.Read(e.BlockLBA(b), 1)
}

// logged lists the entries of the records written since mark that name chunk c, in log order.
func (h *harness) logged(mark int, c core.ChunkID) []string {
	var out []string
	for _, r := range h.records[mark:] {
		for _, e := range r.entries {
			if e.Kind == disklog.EntryBlob || e.Chunk != c {
				continue
			}
			switch e.Kind {
			case disklog.EntryWrite:
				out = append(out, fmt.Sprintf("write %d+%d v%#x", e.First, e.Count, e.Version))
			case disklog.EntrySlot:
				out = append(out, fmt.Sprintf("slot %d of %d v%#x", e.Slot, e.Segment, e.Version))
			case disklog.EntryPunch:
				out = append(out, fmt.Sprintf("punch %d+%d v%#x", e.First, e.Count, e.Version))
			case disklog.EntryFreeze:
				out = append(out, fmt.Sprintf("freeze v%#x e%d", e.Version, e.Epoch))
			}
		}
	}
	return out
}

// chunksOf is the chunk IDs of cs.
func chunksOf(cs []PoolChunk) []core.ChunkID {
	ids := make([]core.ChunkID, len(cs))
	for i, c := range cs {
		ids[i] = c.Chunk
	}
	return ids
}
