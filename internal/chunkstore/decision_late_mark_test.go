package chunkstore

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

const lateSegment = 256

// lateMark is a disk that wrote V and then W, versions MakeVersion(3, 1) and (3, 2), of chunk b and then the PG's decision 4, which lists missing and says
// images of what it keeps, the first of them in the record before the marker's. The marker's record begins two blocks before the end of its segment, whose
// others the checkpoint holds, or with first set is the first of its segment. A sector of its header rotted, and a start took the decision and marked it; with
// first set that start lost power once anything was durable after the mark. header is the segment's first block.
func lateMark(t *testing.T, first bool, missing, images []ChunkVersion) (h *harness, b core.ChunkID, header core.LBA) {
	t.Helper()
	cfg := testConfig()
	cfg.Log.MaxRecordBytes = 16 * core.BlockSize
	// The starts are an older release's: a replay point is past the mark once this one's own record follows it.
	cfg.Log.Plants.LSNsGivenAgain = true
	h = newHarnessOn(t, cfg, disklog.Geometry{SegmentBlocks: lateSegment, SegmentCount: 512})
	h.merging = true
	h.s.SetSessions(SessionTable{Next: 1})
	h.inv.Off(invReplay)
	h.inv.Off(invReads)
	h.inv.Off(invAcked)
	b = core.ChunkID{Volume: 1, Inode: 7, Index: 2}
	h.sync(h.persist(0, 1, 3, nil))
	h.sync(h.numbered(b, 0, 1, MakeVersion(3, 1), 1))
	h.sync(h.numbered(b, 0, 1, MakeVersion(3, 2), 2))
	floor, short := uint64(0), uint64(2)
	if first {
		short = 1
	}
	for i := uint32(1); floor == 0; i++ {
		at, hd := newestRecord(h.disk, lateSegment)
		left := lateSegment - uint64(at)%lateSegment - uint64(hd.Layout.Blocks())
		switch {
		case left == short:
			floor = hd.Record.LSN
			continue
		case i > 60:
			t.Fatal("no segment ends as short")
		}
		n := uint16(14)
		if left <= 17 && left > short+1 {
			n = uint16(min(left-short-1, 14))
		}
		h.sync(h.numbered(core.ChunkID{Volume: 1, Inode: 9, Index: 1}, 0, n, MakeVersion(3, i), byte(i)))
	}
	for i := 0; h.s.Log().ReplayFloor() < floor; i++ {
		if i > 400 {
			t.Fatal("no checkpoint holds the segment")
		}
		if !h.s.checkpointing {
			h.s.beginCheckpoint(&h.ctx, true, &h.out)
		}
		h.endCheckpoint()
	}
	id := h.id()
	h.s.Persist(&h.ctx, id, testPool, 0, 1, 4, missing, images, &h.out)
	h.take()
	h.sync(id)
	at, _ := newestRecord(h.disk, lateSegment)
	h.tearNewest(disklog.EntryDecision)
	if first {
		_, mark := newestRecord(h.disk, lateSegment)
		h.replaying = func() {
			h.replaying = nil
			for hd := mark; !h.s.Serving() || hd.Record.LSN <= mark.Record.LSN; _, hd = newestRecord(h.disk, lateSegment) {
				if !h.step() {
					t.Fatal("the start logs nothing")
				}
			}
			h.queue = nil
		}
	}
	restart(h)
	if d := h.s.Decided(testPool, 0, 1); d != 4 || h.s.LostPG(testPool, 0, 1) {
		t.Fatalf("the first start names decision %d, lost %v; want 4, not lost", d, h.s.LostPG(testPool, 0, 1))
	}
	return h, b, at / lateSegment * lateSegment
}

func (h *harness) endCheckpoint() {
	h.t.Helper()
	h.take()
	h.settle()
	for h.s.checkpointing {
		h.s.OnLog(&h.ctx, nil, &h.out)
		h.take()
		h.settle()
	}
}

func (h *harness) zero(at core.LBA) { h.disk.Put(at, make([]byte, core.BlockSize)) }

// Interval 5's decision and a write under it are durable in the segment after the mark's. Then the mark's segment loses its header, to a failed read or as
// zeros, and the disk starts again: it holds the write, and is not lost, as the checkpoint of the start that took decision 4 holds that one.
// With lateTaken (epoch's neg-decision-late) decision 4 comes over the write, which goes.
func TestATakenDecisionBehindALostSegmentHeaderDropsNoLaterWrite(t *testing.T) {
	t.Parallel()
	unreadable := func(h *harness, header core.LBA) { h.disk.StickyBad(header, header, sim.FailIO) }
	for name, x := range map[string]struct {
		damage func(h *harness, header core.LBA)
		late   bool
	}{
		"whole":                 {func(*harness, core.LBA) {}, false},
		"unreadable":            {unreadable, false},
		"zeros":                 {(*harness).zero, false},
		"unreadable, lateTaken": {unreadable, true},
		"zeros, lateTaken":      {(*harness).zero, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b, w := core.ChunkID{Volume: 1, Inode: 7, Index: 2}, MakeVersion(5, 1)
			h, _, header := lateMark(t, false, []ChunkVersion{{Chunk: core.ChunkID{Volume: 1, Inode: 5}, Version: 1}}, []ChunkVersion{{Chunk: b, Version: MakeVersion(3, 2)}})
			h.sync(h.persist(0, 1, 5, nil))
			h.sync(h.numbered(b, 0, 1, w, 5))
			x.damage(h, header)
			h.plant.lateTaken = x.late
			h.crashIf = nil
			h.disk.Crash(func(int, core.LBA) bool { return false })
			h.recoverStore(disklog.ModeOpen)
			d, lost := h.s.Decided(testPool, 0, 1), h.s.LostPG(testPool, 0, 1)
			top := h.s.newestWhole(testPool, b)
			if x.late {
				if top == w {
					t.Error("the disk still holds the write")
				}
				return
			}
			if top != w || lost || d != 5 {
				t.Errorf("the disk names decision %d, lost %v, and its newest whole version is %#x; want 5, not lost, and %#x", d, lost, top, w)
			}
		})
	}
}

// The first checkpoint of the start that takes the decision holds it, so later starts, which replay from it, name it with or without the mark.
func TestATakenDecisionIsInTheFirstCheckpointAfterIt(t *testing.T) {
	t.Parallel()
	h, _, header := lateMark(t, false, []ChunkVersion{{Chunk: core.ChunkID{Volume: 1, Inode: 5}, Version: 1}}, []ChunkVersion{{Chunk: core.ChunkID{Volume: 1, Inode: 7, Index: 2}, Version: MakeVersion(3, 2)}})
	h.endCheckpoint()
	h.sync(h.numbered(core.ChunkID{Volume: 1, Inode: 9, Index: 1}, 0, 1, MakeVersion(3, 99), 9))
	eachRecord(h.disk, header, lateSegment, lateSegment, func(_ core.LBA, hd disklog.RecordHeader) {
		if floor := h.s.Log().ReplayFloor(); hd.Doubt && floor != hd.Record.Durable {
			t.Fatalf("later starts replay from LSN %d, want from the mark's %d", floor, hd.Record.Durable)
		}
	})
	for range 2 {
		restart(h)
		if d := h.s.Decided(testPool, 0, 1); d != 4 || h.s.LostPG(testPool, 0, 1) {
			t.Fatalf("a later start names decision %d, lost %v; want 4, not lost", d, h.s.LostPG(testPool, 0, 1))
		}
	}
}

// Decision 4 lists a chunk, or says which image of it the disk holds. The start that takes it from its damaged record loses power before a checkpoint of its
// own ends, and the header of the mark's segment goes. The next start finds the decision behind what it replayed: it answers lost, and claims that
// chunk whole at no version, whatever restarts come first, until the PG's next decision. It may list the chunk no more, or hold a write again that decision 4 dropped.
// With lateSkipped (epoch's neg-decision-skipped) it vouches for the chunk.
func TestADecisionFoundTooLateIsLostWithTheChunksItNamed(t *testing.T) {
	t.Parallel()
	c, w := core.ChunkID{Volume: 1, Inode: 7, Index: 2}, MakeVersion(3, 2)
	other := []ChunkVersion{{Chunk: core.ChunkID{Volume: 1, Inode: 5}, Version: 1}}
	named := []ChunkVersion{{Chunk: c, Version: w}}
	for name, x := range map[string]struct {
		missing, images []ChunkVersion
		skipped         bool
	}{
		"an image in its own record":     {missing: other, images: named},
		"a list in its own record":       {missing: slices.Concat(other, named)},
		"a list in the record before it": {missing: named},
		"an image, lateSkipped":          {missing: other, images: named, skipped: true},
		"a list, lateSkipped":            {missing: named, skipped: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, _, header := lateMark(t, true, x.missing, x.images)
			h.zero(header)
			h.plant.lateSkipped = x.skipped
			for range 2 {
				restart(h)
				peer, _, err := h.s.PeerState(testPool, 0, 1, nil)
				if err != nil {
					t.Fatal(err)
				}
				i := slices.IndexFunc(peer, func(p ChunkPeer) bool { return p.Chunk == c })
				if x.skipped {
					if h.s.LostPG(testPool, 0, 1) || i < 0 || peer[i].Doubt != 0 {
						t.Fatalf("lost %v, report %+v; want no word of the decision", h.s.LostPG(testPool, 0, 1), peer)
					}
					return
				}
				if !h.s.LostPG(testPool, 0, 1) || i < 0 || peer[i].Whole != 0 || peer[i].Doubt != w {
					t.Fatalf("lost %v, report %+v; want lost, and the chunk whole at no version and %#x in doubt", h.s.LostPG(testPool, 0, 1), peer, w)
				}
			}
			h.sync(h.persist(0, 1, 6, nil))
			if h.s.LostPG(testPool, 0, 1) {
				t.Error("lost still after the PG's next decision")
			}
		})
	}
}

// A chunk that a decision found too late names is in doubt at the newest version the disk logged of it, which its index maps or replay holds. A list no decision
// followed names none.
func TestADecisionFoundTooLateDoubtsTheNewestVersionLogged(t *testing.T) {
	t.Parallel()
	for _, held := range []bool{false, true} {
		h, b, v := decisionStore(t)
		if held {
			v = MakeVersion(5, 1)
			h.s.held, h.s.heldAt = append(h.s.held, item{entry: disklog.Entry{Kind: disklog.EntryWrite, Pool: testPool, Chunk: b, Version: v}}), nil
		}
		named := disklog.MissingEntry(testPool, b, MakeVersion(2, 1), 4)
		h.s.lost.passed = []disklog.TakenDecision{{Entries: []disklog.Entry{named, disklog.DecisionEntry(testPool, 0, 1, 4)}}}
		h.s.passedLost()
		if a := h.s.lost.after; len(a) != 1 || a[0].Chunk != b || a[0].Version != v {
			t.Errorf("held %v: in doubt are %+v, want the chunk at %#x", held, a, v)
		}
		h.s.lost = lostRecord{}
		h.s.ix.unmarked = append(h.s.ix.unmarked, named)
		if h.s.passedLost(); len(h.s.lost.after) != 0 {
			t.Errorf("with no decision found late %+v are in doubt, of a list no marker followed", h.s.lost.after)
		}
	}
}
