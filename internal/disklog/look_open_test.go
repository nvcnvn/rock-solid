package disklog_test

import (
	"errors"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// A disk is started idle a few times, each start leaving its own empty record in the same segment, and then takes a write. The next start reads the
// first two blocks of that segment as zeros, once.
func TestAWriteBehindSeveralStartsEmptyRecordsIsNotWrittenOver(t *testing.T) {
	for idle := 1; idle <= 4; idle++ {
		for _, use := range []string{"checkpoint", "write"} {
			h := slotHarness(t, core.BlocksPerChunk, 24, testConfig(0))
			for range idle {
				h.crashLanding()
				h.reopen()
			}
			h.put(disklog.Hot, h.chunkWrite(2, 0, 1, 2))
			seg := h.laneOpen("hot")
			h.crashLanding()
			h.startMisreadingOnce(seg)
			if h.log.Err() != nil {
			} else if use == "checkpoint" {
				h.checkpointAll()
			} else {
				h.submit(disklog.Hot, h.chunkWrite(3, 0, 1, 3))
				h.run()
			}
			err := h.log.Err()
			h.crashLanding()
			res := h.recover(disklog.ModeOpen)
			if res.err != nil || !res.holds(2) && len(res.outranked) == 0 && res.lost == 0 {
				t.Errorf("%d idle starts, %s: an acknowledged write in segment %d is gone with no word, the log %v: %v", idle, use, seg, err, res)
			}
		}
	}
}

// startMisreadingOnce starts the disk with the first read of the first two blocks of seg returning zeros, and every later one what is there.
func (h *harness) startMisreadingOnce(seg uint32) {
	h.t.Helper()
	at, reads := h.geo.LBA(seg, 0), 0
	h.wrong = map[core.LBA][]byte{at: make([]byte, core.BlockSize), at + 1: make([]byte, core.BlockSize)}
	h.failWhen = func(a core.Action) core.DiskError {
		if a.Kind == core.ActDiskRead && a.LBA <= at+1 && at < a.LBA+core.LBA(a.Len/core.BlockSize) {
			if reads++; reads == 2 {
				clear(h.wrong)
			}
		}
		return core.DiskOK
	}
	h.recover(disklog.ModeOpen)
	h.failWhen = nil
	clear(h.wrong)
}

// After a log stopped at its second look, the disk opens at each start, calls the record lost until a checkpoint, never after, and stops no more.
func TestADiskThatStoppedAtASecondLookOpensFromThenOn(t *testing.T) {
	h, seg := unseenSegment(t)
	h.submit(disklog.Cold, h.chunkWrite(3, 0, 1, 3))
	h.run()
	var misread *disklog.MisreadError
	if !errors.As(h.log.Err(), &misread) || misread.Segment != seg {
		t.Fatal(h.log.Err())
	}
	for i := range uint32(7) {
		h.crashLanding()
		lost := 1
		if i > 3 {
			lost = 0
		}
		if res := h.recover(disklog.ModeOpen); res.err != nil || len(res.outranked) != lost {
			t.Fatalf("start %d: %v, outranked %v, want %d", i, res, res.outranked, lost)
		}
		h.put(disklog.Cold, h.chunkWrite(20+i, 0, 1, 1))
		if i >= 3 {
			h.checkpointAll()
			h.put(disklog.Hot, h.chunkWrite(30, 0, 1, 1)) // Its segment names the checkpoint.
		}
		if h.log.Err() != nil {
			t.Fatalf("start %d: %v", i, h.log.Err())
		}
	}
}

// bigDisk is a start of a disk of many segments, none of them looked at again yet.
func bigDisk(t *testing.T, segments uint32) *harness {
	t.Helper()
	cfg := testConfig(0)
	cfg.MaxReplayBytes = 256 << 10
	h := slotHarness(t, core.BlocksPerChunk, segments, cfg)
	h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
	h.crashLanding()
	h.reopen()
	return h
}

// Writes go on while the segments of a big disk are looked at. In each turn a round lands, with the next one queued behind it, and every look in flight at
// its start. Writes wait at most for the looks that a checkpoint still finds undone, 16 a turn, and for none where the disk was idle for as long before.
func TestWritesGoOnWhileABigDisksSegmentsAreLookedAt(t *testing.T) {
	const segments, together = 1600, 16
	for _, idle := range []bool{false, true} {
		h := bigDisk(t, segments)
		looks := func() {
			for range len(h.looks) {
				h.lookOne()
			}
		}
		for i := 0; idle && i < segments/together+1; i++ {
			looks()
		}
		beside, still := 0, 0
		for v := uint32(2); h.log.Manifest().IsNone(); v++ {
			if h.log.Err() != nil || v > 2*segments {
				t.Fatalf("idle %v: no checkpoint ends: %v", idle, h.log.Err())
			}
			if h.log.CheckpointDue() {
				if err := h.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: indexOwner, ReplayLSN: h.acked()}}); err != nil {
					t.Fatal(err)
				}
				if err := h.log.EndCheckpoint(&h.ctx, &h.out); err != nil {
					t.Fatal(err)
				}
				h.absorb()
			}
			for h.log.Queued() < 2 {
				if _, err := h.log.Submit(&h.ctx, disklog.Hot, h.chunkWrite(v, 0, 8, uint64(v)), &h.out); err != nil {
					t.Fatal(err)
				}
				h.absorb()
			}
			switch n := len(h.looks); {
			case n > together:
				t.Fatalf("%d looks in flight", n)
			case len(h.pending) == 0:
				still++
			case !h.log.WaitsForLook():
				if beside += n; n > 1 && v > 3 { // The first round finds those of the idle log in flight.
					t.Fatalf("idle %v: %d looks in flight beside a round, and nothing waits for them", idle, n)
				}
			}
			looks()
			for range min(2, len(h.pending)) {
				h.step(0)
			}
		}
		t.Logf("idle %v: %d looks beside rounds before the checkpoint, writes stood still for %d turns", idle, beside, still)
		if idle && still > 0 || still > segments/together || !idle && beside == 0 {
			t.Errorf("idle %v: %d looks beside rounds before the checkpoint, writes stood still for %d turns", idle, beside, still)
		}
	}
}

// A drive answers every write before the reads of the second looks: no manifest is written while one is left, or a power cut would leave a checkpoint
// that passes a segment nobody looked at.
func TestNoManifestIsWrittenBeforeTheLastSecondLook(t *testing.T) {
	h := slotHarness(t, 2*core.BlocksPerChunk, 24, testConfig(0))
	h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
	h.checkpointAll() // The lane of checkpoints has a segment with room.
	h.put(disklog.Hot, h.chunkWrite(3, 0, 1, 3))
	h.put(disklog.Cold, h.chunkWrite(2, 0, 1, 2))
	seg := h.laneOpen("cold")
	h.crashLanding()
	h.startUnseeing(seg)
	was := h.log.Manifest()
	if err := h.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: indexOwner, ReplayLSN: h.acked()}}); err != nil {
		t.Fatal(err)
	}
	if err := h.log.EndCheckpoint(&h.ctx, &h.out); err != nil {
		t.Fatal(err)
	}
	h.absorb()
	for len(h.pending) > 0 {
		h.step(0)
	}
	if h.log.Manifest() != was || len(h.looks) == 0 {
		t.Errorf("the manifest was %v and is %v, with %d second looks unanswered", was, h.log.Manifest(), len(h.looks))
	}
}

// Beside a round in flight one look is, and all 16 once the checkpoint has ended and waits for them, not while it is under way.
func TestAllLooksGoOutForACheckpointThatWaits(t *testing.T) {
	h := bigDisk(t, 400)
	h.submit(disklog.Hot, h.chunkWrite(2, 0, 1, 2))
	if err := h.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: indexOwner, ReplayLSN: h.acked()}}); err != nil {
		t.Fatal(err)
	}
	for range 20 {
		h.lookOne()
	}
	if len(h.looks) != 1 || h.log.InFlight() != 1 {
		t.Fatalf("%d looks beside %d rounds, want one of each", len(h.looks), h.log.InFlight())
	}
	if err := h.log.EndCheckpoint(&h.ctx, &h.out); err != nil {
		t.Fatal(err)
	}
	if h.absorb(); len(h.looks) != 16 || h.log.InFlight() != 1 {
		t.Errorf("%d looks beside %d rounds once the checkpoint waits, want 16", len(h.looks), h.log.InFlight())
	}
}

// A log to be closed asks for no more looks than are in flight, or a big disk would keep its owner waiting.
func TestALogToBeClosedLooksNoFurther(t *testing.T) {
	h := bigDisk(t, 400)
	if err := h.log.Close(&h.ctx, &h.out); !errors.Is(err, disklog.ErrBusy) {
		t.Fatalf("closed with reads in flight: %v", err)
	}
	for n := range 16 {
		if !h.lookOne() {
			t.Fatalf("%d looks were in flight", n)
		}
	}
	if err := h.log.Close(&h.ctx, &h.out); err != nil {
		t.Fatalf("still reading: %v", err)
	}
}

// A log that has not begun reads nothing that nobody waits for: its owner may refuse it yet.
func TestALogLooksAtNothingBeforeItBegins(t *testing.T) {
	h := slotHarness(t, core.BlocksPerChunk, 24, testConfig(0))
	h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
	h.crashLanding()
	h.unbegun = true
	h.reopen()
	h.log.OnEvent(&h.ctx, &core.Event{}, &h.out)
	if h.absorb(); len(h.pending)+len(h.looks) > 0 {
		t.Errorf("reads in flight: %+v, %+v", h.pending, h.looks)
	}
}

// The oldest I/O of the log is a second look where one was issued before a write in flight, and the write where that is older.
func TestTheOldestIOIsALookOrAWrite(t *testing.T) {
	h := bigDisk(t, 400)
	h.ctx.Now += 5_000
	h.submit(disklog.Hot, h.chunkWrite(2, 0, 1, 2))
	h.ctx.Now += 1_000
	if age := h.log.Oldest(h.ctx.Now); age < 6_000 {
		t.Errorf("a look of 6 ms ago and a write of 1 ms ago: the oldest is %d us old", age)
	}
	for len(h.looks) > 1 { // They end; beside the round one more goes out.
		h.lookOne()
	}
	h.ctx.Now += 3_000
	for h.lookOne() && len(h.looks) == 0 {
	}
	write, look := h.log.Oldest(h.ctx.Now), len(h.looks)
	if write < 4_000 || look != 1 {
		t.Errorf("a write of 4 ms ago and %d newer looks: the oldest is %d us old", look, write)
	}
}

// A whole chunk opens no segment of the reserve for its slot.
func TestASlotOpensNoSegmentOfTheReserve(t *testing.T) {
	cfg := testConfig(0)
	cfg.NoReserve, cfg.Reserve = false, 8
	h := slotHarness(t, core.BlocksPerChunk, 14, cfg)
	h.crashLanding()
	h.reopen()
	h.run()
	for v := uint32(10); h.log.FreeSegments() > cfg.Reserve; v++ {
		if !h.log.SlotAvailable(h.pool, core.NoBuf) {
			t.Fatalf("no slot with %d segments free", h.log.FreeSegments())
		}
		h.submit(disklog.Hot, h.whole(v, 1, chunkData(v, 1)))
		h.run()
	}
	if h.log.SlotAvailable(h.pool, core.NoBuf) {
		t.Errorf("a slot with %d segments free and a reserve of %d", h.log.FreeSegments(), cfg.Reserve)
	}
}

// A write that may not open the reserve finds no room at once, for the cleaner to make some, not once the second looks at the reserve are done.
func TestAWriteWithTheReserveAloneFreeWaitsForNoLook(t *testing.T) {
	cfg := testConfig(0)
	cfg.NoReserve, cfg.Reserve = false, 22
	h := slotHarness(t, core.BlocksPerChunk, 24, cfg)
	h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
	h.crashLanding()
	h.reopen()
	h.victim = true
	if _, err := h.log.Submit(&h.ctx, disklog.Cold, h.chunkWrite(2, 0, 1, 2), &h.out); err != nil {
		t.Fatal(err)
	}
	h.absorb()
	if h.log.FreeSegments() != cfg.Reserve || len(h.looks) == 0 || !h.log.Stalled() {
		t.Errorf("%d segments free, %d looks in flight, waiting for room %v", h.log.FreeSegments(), len(h.looks), h.log.Stalled())
	}
}
