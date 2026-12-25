package disklog_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

func TestReserveSegments(t *testing.T) {
	const mib = 1 << 20
	for _, c := range []struct {
		segmentBytes uint64
		workers      int
		want         uint32
	}{
		{64 * mib, 1, 9},
		{64 * mib, 2, 10},
		{32 * mib, 1, 12},
		{256 << 10, 1, 774},
	} {
		if got := disklog.ReserveSegments(64*mib, 64*mib, c.workers, uint32(c.segmentBytes/core.BlockSize)); got != c.want {
			t.Errorf("%d-byte segments, %d merge workers: reserve %d, want %d", c.segmentBytes, c.workers, got, c.want)
		}
	}
}

func TestReserveFromSettings(t *testing.T) {
	h := formatted(t, gib, disklog.DefaultConfig())
	if got := h.log.Reserve(); got != 774 {
		t.Fatalf("1 GiB disk of 256 KiB segments at the default settings: reserve %d, want 774", got)
	}
	h.close()
	cfg := disklog.DefaultConfig()
	cfg.Reserve = 3
	h = formatted(t, gib, cfg)
	if got := h.log.Reserve(); got != 3 {
		t.Fatalf("reserve %d with 3 set, want 3", got)
	}
	h.close()
	h = formatted(t, gib, testConfig(0))
	if got := h.log.Reserve(); got != 0 {
		t.Fatalf("reserve %d with none asked for, want 0", got)
	}
	h.close()

	cfg = disklog.DefaultConfig()
	cfg.MaxReplayBytes, cfg.CompactionStepBytes = 8*core.BlockSize, core.BlockSize
	h = formatted(t, 72*core.BlockSize, cfg)
	if got := h.log.Reserve(); got != 11 {
		t.Fatalf("17 usable 4-block segments, max_replay_bytes 8 blocks, a 1-block step: reserve %d, want 11", got)
	}
	for i := range 6 {
		h.put(disklog.Hot, h.write(uint32(i), 1, uint64(i)))
	}
	if err := h.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: runOwner, ReplayLSN: 6}}); err != nil {
		t.Fatal(err)
	}
	if err := h.log.EndCheckpoint(&h.ctx, &h.out); err != nil {
		t.Fatal(err)
	}
	h.absorb()
	h.run()
	if done := h.eventsOf(disklog.CheckpointDone); len(done) != 1 || done[0].Manifest.Segment != 7 {
		t.Fatalf("manifest %+v", done)
	}
	h.victim = true
	h.trace = nil
	h.submit(disklog.Hot, h.write(6, 1, 6))
	if len(h.trace) != 0 || !h.log.Stalled() {
		t.Fatalf("a write opened a segment with only the reserve free: %v", h.trace)
	}
	h.log.FailStalled(&h.ctx, &h.out)
	h.absorb()
	h.victim = false
	h.close()
	h.reopen()
	if got := h.log.Reserve(); got != 11 {
		t.Fatalf("reserve %d after open, want 11", got)
	}
	h.victim = true
	h.trace = nil
	h.submit(disklog.Cold, disklog.Item{Entry: disklog.PunchEntry(1, testChunk, 7, 0, core.BlocksPerChunk)})
	if len(h.trace) != 0 || !h.log.Stalled() {
		t.Fatalf("after a restart a punch went into the reserve: %v", h.trace)
	}
	h.log.FailStalled(&h.ctx, &h.out)
	h.absorb()
	h.close()
}

func TestBadReserveSettingsAreRefused(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name     string
		disk     uint64
		geometry bool
		set      func(*disklog.Config)
	}{
		{"reserve of a 64 MiB disk of 16 KiB segments", 64 << 20, true, func(*disklog.Config) {}},
		{"no reserve and a reserve", gib, false, func(c *disklog.Config) { c.NoReserve, c.Reserve = true, 2 }},
		{"negative merge workers", gib, false, func(c *disklog.Config) { c.MergeWorkers = -1 }},
		{"more merge workers than lanes", gib, false, func(c *disklog.Config) { c.MergeWorkers = disklog.MaxMergeWorkers + 1 }},
		{"more merge workers than lanes with a reserve set", gib, false, func(c *disklog.Config) { c.Reserve, c.MergeWorkers = 3, disklog.MaxMergeWorkers+1 }},
		{"no compaction step", gib, false, func(c *disklog.Config) { c.CompactionStepBytes = 0 }},
	} {
		name, cfg := c.name, disklog.DefaultConfig()
		c.set(&cfg)
		h := blankHarness(t, c.disk, 1<<20, cfg)
		if _, err := disklog.Format(&h.ctx, h.cfg, disklog.Superblock{LogID: testLogID, Geometry: h.geo}, firstIO, &h.out); !errors.Is(err, disklog.ErrBadConfig) {
			t.Fatalf("format, %s: %v", name, err)
		}
		if h.pool.Live() != 0 {
			t.Fatalf("format, %s: %d buffers left allocated", name, h.pool.Live())
		}
		h = formatted(t, c.disk, testConfig(0))
		h.put(disklog.Hot, h.write(0, 2, 1))
		h.close()
		h.cfg = cfg
		h.cfg.Check = true
		if c.geometry {
			if res := h.recover(disklog.ModeOpen); !errors.Is(res.err, disklog.ErrBadConfig) {
				t.Fatalf("open, %s: %v", name, res.err)
			}
			continue
		}
		if _, err := disklog.Recover(&h.ctx, h.cfg, h.disk.Blocks(), disklog.ModeOpen, firstIO, &h.out); !errors.Is(err, disklog.ErrBadConfig) || len(h.out.Actions) != 0 || h.pool.Live() != 0 {
			t.Fatalf("open, %s: %v with %d actions and %d buffers", name, err, len(h.out.Actions), h.pool.Live())
		}
	}
}

func TestReserveSetDirectlyNeedsNoMergeSettings(t *testing.T) {
	for _, set := range []func(*disklog.Config){
		func(c *disklog.Config) { c.Reserve = 3 },
		func(c *disklog.Config) { c.NoReserve = true },
	} {
		cfg := disklog.DefaultConfig()
		cfg.MergeWorkers, cfg.CompactionStepBytes = 0, 0
		set(&cfg)
		h := formatted(t, gib, cfg)
		h.put(disklog.Hot, h.write(0, 2, 1))
		h.close()
		h.reopen()
		h.close()
	}
}

func TestReserveLeavingNoSegmentIsRefused(t *testing.T) {
	cfg := testConfig(0)
	cfg.NoReserve, cfg.Reserve = false, 3
	h := blankHarness(t, 16*core.BlockSize, 1<<20, cfg)
	if _, err := disklog.Format(&h.ctx, h.cfg, disklog.Superblock{LogID: testLogID, Geometry: h.geo}, firstIO, &h.out); !errors.Is(err, disklog.ErrBadConfig) {
		t.Fatalf("format with a reserve of every usable segment: %v", err)
	}
	if h.pool.Live() != 0 {
		t.Fatalf("%d buffers left allocated", h.pool.Live())
	}

	h = formatted(t, 16*core.BlockSize, testConfig(0))
	h.put(disklog.Hot, h.write(0, 2, 1))
	h.close()
	h.cfg.NoReserve, h.cfg.Reserve = false, 3
	if res := h.recover(disklog.ModeOpen); !errors.Is(res.err, disklog.ErrBadConfig) {
		t.Fatalf("open with a reserve of every usable segment: %v", res.err)
	}
}

// reserveDisk is a 16-block disk of 3 usable 4-block segments with a reserve of one, whose two
// other segments two 2-block writes fill (LBAs 4 and 8), and a third write held for room.
func reserveDisk(t *testing.T) (*harness, disklog.Ticket) {
	cfg := testConfig(0)
	cfg.NoReserve, cfg.Reserve = false, 1
	h := formatted(t, 16*core.BlockSize, cfg)
	h.victim = true
	for i := range 2 {
		h.put(disklog.Hot, h.write(uint32(i), 2, uint64(i)))
	}
	held := h.submit(disklog.Hot, h.write(2, 2, 2))
	h.wantTrace("write 4+4 io104", "fsync io105", "write 8+4 io106", "fsync io107")
	if !h.log.Stalled() || len(h.eventsOf(disklog.Failed)) != 0 {
		t.Fatalf("stalled %v, events %+v", h.log.Stalled(), h.events)
	}
	h.wantLive(1)
	return h, held
}

func TestFullDiskWaits(t *testing.T) {
	h, held := reserveDisk(t)
	if err := h.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: 5, ReplayLSN: 2}}); err != nil {
		t.Fatal(err)
	}
	it := h.blob(disklog.BlobRun, 5, 10, 1)
	piece, err := h.log.CheckpointPiece(&h.ctx, 5, it.Buf, 10, true, &h.out)
	if err != nil {
		t.Fatal(err)
	}
	h.absorb()
	if err := h.log.EndCheckpoint(&h.ctx, &h.out); err != nil {
		t.Fatal(err)
	}
	h.absorb()
	h.run()
	h.wantTrace("write 4+4 io104", "fsync io105", "write 8+4 io106", "fsync io107",
		"write 12+3 io108", "fsync io109")
	if d := h.eventsOf(disklog.Durable); len(d) != 3 || !slices.Equal(d[2].Tickets, []disklog.Ticket{piece}) || d[2].Segment != 3 {
		t.Fatalf("the piece is not in the reserve segment: %+v", d)
	}
	if !h.log.Stalled() || len(h.eventsOf(disklog.CheckpointDone)) != 0 {
		t.Fatalf("the manifest did not wait for room: %+v", h.events)
	}

	disklog.FreeSegment(h.log, 1, true)
	disklog.FreeSegment(h.log, 2, true)
	disklog.StartRounds(h.log, &h.ctx, &h.out)
	h.absorb()
	h.run()
	h.wantTrace("write 4+4 io104", "fsync io105", "write 8+4 io106", "fsync io107",
		"write 12+3 io108", "fsync io109",
		"write 4+4 io110", "fsync io111", "write 8+3 io112", "fsync io113")
	d := h.eventsOf(disklog.Durable)
	if len(d) != 5 || !slices.Equal(d[3].Tickets, []disklog.Ticket{held}) || len(h.eventsOf(disklog.CheckpointDone)) != 1 {
		t.Fatalf("events %+v", h.events)
	}
	if h.log.Stalled() || len(h.eventsOf(disklog.Failed)) != 0 {
		t.Fatalf("events %+v", h.events)
	}
	h.close()
}

func TestCheckpointFinishesInTheReserve(t *testing.T) {
	cfg := testConfig(0)
	cfg.NoReserve, cfg.Reserve = false, 2
	h := formatted(t, 32*core.BlockSize, cfg)
	h.victim = true
	for i := range 5 {
		h.put(disklog.Hot, h.write(uint32(i), 2, uint64(i)))
	}
	held := h.submit(disklog.Hot, h.write(5, 1, 5))
	if !h.log.Stalled() || len(h.pending) != 0 {
		t.Fatalf("a write opened a reserve segment: %v", h.trace)
	}
	if err := h.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: 5, ReplayLSN: 5}}); err != nil {
		t.Fatal(err)
	}
	it := h.blob(disklog.BlobRun, 5, 10, 1)
	if _, err := h.log.CheckpointPiece(&h.ctx, 5, it.Buf, 10, true, &h.out); err != nil {
		t.Fatal(err)
	}
	h.absorb()
	if err := h.log.EndCheckpoint(&h.ctx, &h.out); err != nil {
		t.Fatal(err)
	}
	h.absorb()
	h.run()
	done := h.eventsOf(disklog.CheckpointDone)
	if len(done) != 1 || done[0].Manifest.Segment != 7 {
		t.Fatalf("checkpoint in the reserve: %+v", h.events)
	}
	if !h.log.Stalled() || slices.ContainsFunc(h.eventsOf(disklog.Durable), func(ev disklog.Event) bool { return slices.Contains(ev.Tickets, held) }) {
		t.Fatalf("the held write went into the reserve: %+v", h.events)
	}

	punch := h.submit(disklog.Cold, disklog.Item{Entry: disklog.PunchEntry(1, testChunk, 7, 0, core.BlocksPerChunk)})
	if len(h.pending) != 0 {
		t.Fatalf("a punch went into the reserve beside the manifest's segment: %v", h.trace)
	}
	h.log.FailStalled(&h.ctx, &h.out)
	h.absorb()
	failed := h.eventsOf(disklog.Failed)
	if len(failed) != 2 || !errors.Is(failed[0].Err, disklog.ErrNoSpace) || !slices.Equal(failed[0].Tickets, []disklog.Ticket{held}) ||
		!errors.Is(failed[1].Err, disklog.ErrNoSpace) || !slices.Equal(failed[1].Tickets, []disklog.Ticket{punch}) {
		t.Fatalf("no victim: %+v", h.events)
	}
	h.wantLive(0)
	h.close()
}

func TestCheckpointWaitsUntilNoVictim(t *testing.T) {
	h, held := reserveDisk(t)
	if err := h.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: 5, ReplayLSN: 2}}); err != nil {
		t.Fatal(err)
	}
	var pieces []disklog.Ticket
	for i := range 2 {
		it := h.blob(disklog.BlobRun, 5, 2*core.BlockSize, uint64(i))
		piece, err := h.log.CheckpointPiece(&h.ctx, 5, it.Buf, 2*core.BlockSize, false, &h.out)
		if err != nil {
			t.Fatal(err)
		}
		h.absorb()
		h.run()
		pieces = append(pieces, piece)
	}
	h.wantTrace("write 4+4 io104", "fsync io105", "write 8+4 io106", "fsync io107", "write 12+4 io108", "fsync io109")
	if !h.log.Stalled() || len(h.eventsOf(disklog.Failed)) != 0 {
		t.Fatalf("a piece with no segment free: %+v", h.events)
	}
	h.log.FailStalled(&h.ctx, &h.out)
	h.absorb()
	failed, cpFailed := h.eventsOf(disklog.Failed), h.eventsOf(disklog.CheckpointFailed)
	if len(cpFailed) != 1 || !errors.Is(cpFailed[0].Err, disklog.ErrNoSpace) || len(failed) != 2 ||
		!slices.Equal(failed[0].Tickets, []disklog.Ticket{held}) || !slices.Equal(failed[1].Tickets, pieces[1:]) {
		t.Fatalf("no victim: %+v", h.events)
	}
	if err := h.log.EndCheckpoint(&h.ctx, &h.out); !errors.Is(err, disklog.ErrNoCheckpoint) {
		t.Fatalf("end after failure: %v", err)
	}
	h.wantLive(0)
	h.close()
}

func TestStallEndsWhenASegmentFrees(t *testing.T) {
	cfg := testConfig(0)
	cfg.NoReserve, cfg.Reserve = false, 2
	h := formatted(t, 32*core.BlockSize, cfg)
	h.victim = true
	for i := range 4 {
		h.put(disklog.Hot, h.write(uint32(i), 2, uint64(i)))
	}
	h.put(disklog.Cold, h.write(4, 1, 4))
	held := h.submit(disklog.Hot, h.write(5, 2, 5))
	if !h.log.Stalled() {
		t.Fatal("a write with only the reserve free is not stalled")
	}
	h.submit(disklog.Cold, disklog.Item{Entry: disklog.PunchEntry(1, testChunk, 6, 0, core.BlocksPerChunk)})
	if h.log.InFlight() != 1 {
		t.Fatalf("the punch did not take the round slot: %v", h.trace)
	}
	disklog.FreeSegment(h.log, 1, true)
	disklog.StartRounds(h.log, &h.ctx, &h.out)
	h.absorb()
	if h.log.Stalled() {
		t.Fatal("stalled with a segment free outside the reserve")
	}
	h.log.FailStalled(&h.ctx, &h.out)
	h.absorb()
	h.run()
	d := h.eventsOf(disklog.Durable)
	if len(h.eventsOf(disklog.Failed)) != 0 || !slices.Equal(d[len(d)-1].Tickets, []disklog.Ticket{held}) || d[len(d)-1].Segment != 1 {
		t.Fatalf("events %+v", h.events)
	}
	h.close()
}

func TestCloseFailsItemsWaitingForRoom(t *testing.T) {
	h, held := reserveDisk(t)
	if err := h.log.Close(&h.ctx, &h.out); err != nil {
		t.Fatal(err)
	}
	h.absorb()
	if failed := h.eventsOf(disklog.Failed); len(failed) != 1 || !errors.Is(failed[0].Err, disklog.ErrClosed) ||
		!slices.Equal(failed[0].Tickets, []disklog.Ticket{held}) || h.pool.Live() != 0 {
		t.Fatalf("close with a write waiting for room: %+v, %d buffers live", h.events, h.pool.Live())
	}
}

// The checkpoint's pieces go to the metadata stream, so while they fill a segment of the
// reserve an ordinary cold item opens a segment of its own beside them, outside the reserve.
func TestColdItemsGoBesideTheCheckpointInTheReserve(t *testing.T) {
	cfg := testConfig(0)
	cfg.NoReserve, cfg.Reserve = false, 4093
	cfg.CommitDepth = 2
	h := formatted(t, gib, cfg)
	h.put(disklog.Cold, h.write(0, 62, 0))
	h.put(disklog.Cold, h.write(1, 62, 1))
	if err := h.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: 5, ReplayLSN: 2}}); err != nil {
		t.Fatal(err)
	}
	piece := func(seed uint64) disklog.Ticket {
		it := h.blob(disklog.BlobRun, 5, 100, seed)
		tk, err := h.log.CheckpointPiece(&h.ctx, 5, it.Buf, 100, false, &h.out)
		if err != nil {
			t.Fatal(err)
		}
		h.absorb()
		return tk
	}
	first := piece(1)
	disklog.FreeSegment(h.log, 1, true)
	disklog.FreeSegment(h.log, 2, true)
	second := piece(2)
	cold := h.submit(disklog.Cold, h.write(2, 1, 2))
	if h.log.Queued() != 1 || h.log.InFlight() != 2 || h.log.Stalled() {
		t.Fatalf("beside the second piece: %d queued, %d in flight, stalled %v", h.log.Queued(), h.log.InFlight(), h.log.Stalled())
	}
	h.run()
	d := h.eventsOf(disklog.Durable)
	got := func(i int) (disklog.Ticket, uint32) { return d[len(d)-3+i].Tickets[0], d[len(d)-3+i].Segment }
	for i, want := range []struct {
		tk  disklog.Ticket
		seg uint32
	}{{first, 3}, {cold, 1}, {second, 3}} {
		if tk, seg := got(i); tk != want.tk || seg != want.seg {
			t.Fatalf("round %d is ticket %d in segment %d, want %d in %d: %+v", i, tk, seg, want.tk, want.seg, d)
		}
	}
	h.close()
}

// With no segment free outside the reserve, the round naming the newest manifest opens one
// segment of the reserve, so the floor can pass, and the next round appends to it.
func TestNamingWithOnlyTheReserveFreeTakesOneReserveSegment(t *testing.T) {
	cfg := disklog.DefaultConfig()
	cfg.MaxReplayBytes, cfg.CompactionStepBytes = 8*core.BlockSize, core.BlockSize
	h := formatted(t, 72*core.BlockSize, cfg)
	for i := range 6 {
		h.put(disklog.Hot, h.write(uint32(i), 1, uint64(i)))
	}
	if err := h.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: runOwner, ReplayLSN: 6}}); err != nil {
		t.Fatal(err)
	}
	if err := h.log.EndCheckpoint(&h.ctx, &h.out); err != nil {
		t.Fatal(err)
	}
	h.absorb()
	h.run()
	done := h.eventsOf(disklog.CheckpointDone)
	free := h.log.FreeOutsideReserve()
	if len(done) != 1 || free > 0 || h.log.NamedLSN() == done[0].Manifest.LSN {
		t.Fatalf("manifest %+v, %d free outside the reserve, named %d", done, h.log.FreeOutsideReserve(), h.log.NamedLSN())
	}
	h.log.NameNewest()
	h.put(disklog.Hot, h.write(6, 1, 6))
	h.put(disklog.Hot, h.write(7, 1, 7))
	if h.log.Stalled() || h.log.NamedLSN() != done[0].Manifest.LSN || h.log.FreeOutsideReserve() != free-1 {
		t.Fatalf("stalled %v, named %d of manifest %d, %d free outside the reserve", h.log.Stalled(), h.log.NamedLSN(), done[0].Manifest.LSN, h.log.FreeOutsideReserve())
	}
	h.close()
}

// With no segment free outside the reserve, a PG's decision, which lets the replay floor pass the
// writes replay held, opens a segment of the reserve; ordinary writes never do.
func TestADecisionWithOnlyTheReserveFreeTakesAReserveSegment(t *testing.T) {
	cfg := disklog.DefaultConfig()
	cfg.MaxReplayBytes, cfg.CompactionStepBytes = 16*core.BlockSize, core.BlockSize
	h := formatted(t, 88*core.BlockSize, cfg)
	for i := range 6 {
		h.put(disklog.Hot, h.write(uint32(i), 2, uint64(i)))
	}
	if err := h.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: runOwner, ReplayLSN: 6}}); err != nil {
		t.Fatal(err)
	}
	if err := h.log.EndCheckpoint(&h.ctx, &h.out); err != nil {
		t.Fatal(err)
	}
	h.absorb()
	h.run()
	h.victim = true
	h.submit(disklog.Hot, h.write(6, 1, 6))
	if !h.log.Stalled() {
		t.Fatal("a write opened a segment with only the reserve free")
	}
	h.log.FailStalled(&h.ctx, &h.out)
	h.absorb()
	h.victim = false
	free := h.log.FreeOutsideReserve()
	h.put(disklog.Hot, disklog.Item{Entry: disklog.DecisionEntry(1, 0, 1, 1)})
	if h.log.Stalled() || h.log.FreeOutsideReserve() != free-1 {
		t.Fatalf("stalled %v, %d free outside the reserve, was %d", h.log.Stalled(), h.log.FreeOutsideReserve(), free)
	}
	h.close()
}

// Decisions logged with only the reserve free take the one segment of it lent to them, and a reopen
// does not lend them another: what ordinary lanes took from the reserve is on disk, not in the
// process that lent it.
func TestDecisionsAfterAReopenTakeNoMoreOfTheReserve(t *testing.T) {
	cfg := disklog.DefaultConfig()
	cfg.MaxReplayBytes, cfg.CompactionStepBytes, cfg.Reserve = 64*core.BlockSize, core.BlockSize, 11
	h := formatted(t, 88*core.BlockSize, cfg)
	free := h.log.FreeOutsideReserve()
	decide := func() {
		for i := 0; ; i++ {
			if i == 64 {
				t.Fatal("decisions never failed for room")
			}
			durable := h.log.DurableLSN()
			h.put(disklog.Hot, disklog.Item{Entry: disklog.DecisionEntry(1, 0, 1, 1)})
			if h.log.DurableLSN() == durable {
				return
			}
		}
	}
	decide()
	if got := h.log.FreeOutsideReserve(); got != -1 {
		t.Fatalf("decisions left %d segments free outside the reserve of %d free, want -1", got, free)
	}
	for range 3 {
		h.close()
		h.reopen()
		decide()
	}
	if got := h.log.FreeOutsideReserve(); got < -1 {
		t.Fatalf("decisions took %d segments of the reserve over three reopens, one lent to them", -got)
	}
	h.close()
}

// Once the two lent segments are taken and none is free outside the reserve, a newer manifest has
// no segment to be named in, so naming it for the replay floor (NameNewestIfRoom) must leave items
// appending to their open segments: the last record, a decision, fits the open segment and is
// logged when the manifest is not named. A Raft shard's strict NameNewest still stalls it.
func TestNamingPastTheLentSegmentsLeavesWritesAppending(t *testing.T) {
	for _, strict := range []bool{false, true} {
		cfg := disklog.DefaultConfig()
		cfg.MaxReplayBytes, cfg.CompactionStepBytes = 8*core.BlockSize, core.BlockSize
		h := formatted(t, 72*core.BlockSize, cfg)
		for i := range 6 {
			h.put(disklog.Hot, h.write(uint32(i), 1, uint64(i)))
		}
		for n := range 3 {
			if err := h.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: runOwner, ReplayLSN: h.log.DurableLSN()}}); err != nil {
				t.Fatal(err)
			}
			if err := h.log.EndCheckpoint(&h.ctx, &h.out); err != nil {
				t.Fatal(err)
			}
			h.absorb()
			h.run()
			if strict && n == 2 {
				h.log.NameNewest()
			} else {
				h.log.NameNewestIfRoom()
			}
			durable := h.log.DurableLSN()
			it := disklog.Item{Entry: disklog.DecisionEntry(1, 0, 1, 1)}
			if n < 2 {
				it = h.write(uint32(6+n), 1, uint64(6+n))
			}
			h.put(disklog.Hot, it)
			if logged := h.log.DurableLSN() != durable; logged == (strict && n == 2) {
				t.Fatalf("manifest %d of 3 (strict %v), %d free outside the reserve: the record logged %v", n+1, strict, h.log.FreeOutsideReserve(), logged)
			}
		}
		if !strict {
			h.close()
		}
	}
}

// Two manifests in turn are named from the two lent segments with none free outside the reserve. While the
// header naming the second is on its way to the disk, a record of the other lane that fits no open segment waits for
// it rather than for room, since the replay floor then passes segments a cleaner can free; an owner told of a stall
// would fail it. Once the header is durable and nothing was freed, the record waits for room.
func TestARecordWaitsForTheHeaderNamedFromTheLastLentSegment(t *testing.T) {
	cfg := disklog.DefaultConfig()
	cfg.MaxReplayBytes, cfg.CompactionStepBytes = 8*core.BlockSize, core.BlockSize
	h := formatted(t, 72*core.BlockSize, cfg)
	for i := range 6 {
		h.put(disklog.Hot, h.write(uint32(i), 1, uint64(i)))
	}
	for n := range 2 {
		if err := h.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: runOwner, ReplayLSN: h.log.DurableLSN()}}); err != nil {
			t.Fatal(err)
		}
		if err := h.log.EndCheckpoint(&h.ctx, &h.out); err != nil {
			t.Fatal(err)
		}
		h.absorb()
		h.run()
		h.log.NameNewestIfRoom()
		if n == 0 {
			h.put(disklog.Hot, h.write(6, 1, 6))
		}
	}
	h.victim = true
	h.submit(disklog.Hot, h.write(7, 1, 7))
	h.submit(disklog.Cold, h.write(8, 1, 8))
	if sp := h.log.Space(); sp.Lent != 2 || sp.Naming == 0 || h.log.FreeOutsideReserve() > 0 {
		t.Fatalf("no header naming the manifest is on its way from the last lent segment: %+v", sp)
	}
	if h.log.Stalled() {
		t.Fatal("the log reports a record waiting for room while the header that lets the replay floor pass is on its way")
	}
	h.run()
	if !h.log.Stalled() {
		t.Fatal("the header is durable and no segment free outside the reserve, and the log reports no record waiting for room")
	}
	h.log.FailStalled(&h.ctx, &h.out)
	h.absorb()
	h.close()
}
