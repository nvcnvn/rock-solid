package disklog_test

import (
	"errors"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// unseenSegment is a disk that a start opened without its newest acknowledged write, chunk 2: the write opened a segment, whose first two blocks read as
// zeros at that start and well from then on.
func unseenSegment(t *testing.T) (h *harness, seg uint32) {
	t.Helper()
	h = slotHarness(t, 2*core.BlocksPerChunk, 24, testConfig(0))
	h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
	h.put(disklog.Cold, h.chunkWrite(2, 0, 1, 2))
	seg = h.laneOpen("cold")
	h.crashLanding()
	h.startUnseeing(seg)
	return h, seg
}

// startUnseeing starts the disk with the first two blocks of seg read as zeros at that start alone.
func (h *harness) startUnseeing(seg uint32) {
	h.t.Helper()
	at := h.geo.LBA(seg, 0)
	h.wrong = map[core.LBA][]byte{at: make([]byte, core.BlockSize), at + 1: make([]byte, core.BlockSize)}
	if res := h.recover(disklog.ModeOpen); res.err != nil || res.holds(2) || len(res.outranked) > 0 {
		h.t.Fatalf("the start that misreads segment %d: %v", seg, res)
	}
	clear(h.wrong)
}

// The log stops before it writes over an acknowledged write that its start did not see, or a checkpoint passes it, and the next start says it is lost.
func TestAWriteOneStartDidNotSeeIsNotWrittenOver(t *testing.T) {
	for _, c := range []struct {
		name string
		use  func(h *harness)
	}{
		{"a lane opens its segment", func(h *harness) { h.submit(disklog.Cold, h.chunkWrite(3, 0, 1, 3)) }},
		{"a slot takes it", func(h *harness) {
			for v := range uint32(3) {
				if h.slotReady(core.NoBuf) {
					h.submit(disklog.Hot, h.whole(10+v, 1, chunkData(10+v, 1)))
				}
				h.run()
			}
		}},
		{"a checkpoint passes it", func(h *harness) {
			if err := h.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: indexOwner, ReplayLSN: h.acked()}}); err != nil {
				t.Fatal(err)
			}
			if err := h.log.EndCheckpoint(&h.ctx, &h.out); err != nil {
				t.Fatal(err)
			}
			h.absorb()
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, seg := unseenSegment(t)
			c.use(h)
			h.run()
			var misread *disklog.MisreadError
			if !errors.As(h.log.Err(), &misread) || misread.Segment != seg || misread.LSN == 0 {
				t.Errorf("the log goes on over segment %d: %v", seg, h.log.Err())
			}
			h.crashLanding()
			if res := h.recover(disklog.ModeOpen); res.err != nil || !res.holds(2) && len(res.outranked) == 0 {
				t.Errorf("an acknowledged write is gone with no word: %v", res)
			}
		})
	}
}

// A checkpoint looks at every segment it would pass, also one behind a free segment that a lane takes first.
func TestACheckpointLooksAtEverySegmentItPasses(t *testing.T) {
	h := slotHarness(t, core.BlocksPerChunk, 24, testConfig(0))
	for v := range uint32(3) {
		h.put(disklog.Hot, h.chunkWrite(20+v, 0, 1, 1))
		h.checkpointAll()
	}
	h.put(disklog.Hot, h.chunkWrite(23, 0, 1, 1))
	h.put(disklog.Cold, h.chunkWrite(2, 0, 1, 2))
	seg := h.laneOpen("cold")
	for h.freeBehind() != 0 {
	}
	if h.lowestFree() > seg {
		t.Fatal("no free segment before the cold lane's")
	}
	h.crashLanding()
	h.startUnseeing(seg)
	h.checkpointAll()
	var misread *disklog.MisreadError
	if !errors.As(h.log.Err(), &misread) || misread.Segment != seg {
		t.Errorf("a checkpoint passes segment %d: %v", seg, h.log.Err())
	}
	h.crashLanding()
	if res := h.recover(disklog.ModeOpen); res.err != nil || !res.holds(2) && len(res.outranked) == 0 {
		t.Errorf("an acknowledged write is gone with no word: %v", res)
	}
}

// A segment asked for again while it is looked at is not looked at a second time, when the log may have written there.
func TestASegmentIsNotLookedAtOnceTheLogWritesThere(t *testing.T) {
	h := slotHarness(t, core.BlocksPerChunk, 24, testConfig(0))
	h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
	h.crashLanding()
	h.reopen()
	for range 2 {
		h.log.SlotAvailable(h.pool, core.NoBuf)
		h.log.OnEvent(&h.ctx, &core.Event{}, &h.out)
		h.absorb()
	}
	if _, err := h.log.Submit(&h.ctx, disklog.Cold, h.chunkWrite(3, 0, 1, 3), &h.out); err != nil {
		t.Fatal(err)
	}
	h.absorb()
	h.run()
	if h.log.Err() != nil {
		t.Errorf("the log took its own record for one its start did not see: %v", h.log.Err())
	}
}

// Nor does asking for it again keep a checkpoint from the looks it waits for.
func TestACheckpointEndsWhenASegmentWasAskedForAgain(t *testing.T) {
	h := slotHarness(t, core.BlocksPerChunk, 24, testConfig(0))
	h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
	h.crashLanding()
	h.reopen()
	if err := h.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: indexOwner, ReplayLSN: h.acked()}}); err != nil {
		t.Fatal(err)
	}
	if err := h.log.EndCheckpoint(&h.ctx, &h.out); err != nil {
		t.Fatal(err)
	}
	h.absorb()
	for len(h.pending) > 0 {
		h.log.SlotAvailable(h.pool, core.NoBuf)
		h.step(0)
	}
	if h.log.Manifest().IsNone() {
		t.Error("the checkpoint never ends")
	}
}

// A log that failed while a second look was in flight keeps the error it failed with.
func TestASecondLookAfterTheLogFailedChangesNothing(t *testing.T) {
	h, _ := unseenSegment(t)
	if _, err := h.log.Submit(&h.ctx, disklog.Hot, h.chunkWrite(5, 0, 1, 5), &h.out); err != nil {
		t.Fatal(err)
	}
	h.absorb()
	h.log.SlotAvailable(h.pool, core.NoBuf)
	h.log.OnEvent(&h.ctx, &core.Event{}, &h.out)
	h.absorb()
	h.failWhen = func(a core.Action) core.DiskError {
		if a.Kind == core.ActDiskWrite {
			return core.DiskIO
		}
		return core.DiskOK
	}
	h.run()
	if !errors.Is(h.log.Err(), core.DiskIO) {
		t.Errorf("the log failed on a write, and says %v", h.log.Err())
	}
}

// Nothing is lost with what these segments hold, so the log opens them: a write goes there and is kept.
func TestASecondLookThatFindsNothingLostLetsTheLogGoOn(t *testing.T) {
	record := func(logID uint64, b uint32, seq uint64, entries []disklog.Entry) []byte {
		crcs := 0
		for _, e := range entries {
			crcs += int(e.Count)
		}
		img, err := disklog.AppendHeader(nil, disklog.Record{Place: disklog.Place{LogID: logID, Seq: seq, Offset: b}, LSN: 2, Durable: 1}, entries, make([]uint32, crcs))
		if err != nil {
			t.Fatal(err)
		}
		return img
	}
	write := func(h *harness) []disklog.Entry { return []disklog.Entry{h.chunkWrite(2, 0, 1, 2).Entry} }
	long := func(h *harness) []disklog.Entry { return []disklog.Entry{h.chunkWrite(2, 0, 1023, 2).Entry} } // its header takes two blocks
	for _, c := range []struct {
		name string
		hold func(h *harness) (block1, block2 []byte)
	}{
		{"another log's record", func(h *harness) ([]byte, []byte) { return record(testLogID+1, 1, 9, write(h)), nil }},
		{"another log's record with a long header", func(h *harness) ([]byte, []byte) { return record(testLogID+1, 1, 9, long(h)), nil }},
		{"a record of an earlier use", func(h *harness) ([]byte, []byte) { return record(testLogID, 1, 1, write(h)), nil }},
		{"a record meant for another block", func(h *harness) ([]byte, []byte) { return record(testLogID, 2, 9, write(h)), nil }},
		{"a record with a long header meant for another block", func(h *harness) ([]byte, []byte) { return record(testLogID, 2, 9, long(h)), nil }},
		{"a header that landed in part", func(h *harness) ([]byte, []byte) {
			img := record(testLogID, 1, 9, write(h))
			for i := 40; i < 1200; i++ {
				img[i] ^= 0x5a
			}
			return img, nil
		}},
		{"a start's empty record", func(h *harness) ([]byte, []byte) { return record(testLogID, 1, 9, nil), nil }},
	} {
		t.Run(c.name, func(t *testing.T) { h := secondLookAt(t, c.hold); h.goesOn() })
	}
	t.Run("blocks that fail their read, with an old record in the buffer", func(t *testing.T) {
		h := secondLookAt(t, func(h *harness) ([]byte, []byte) { return nil, nil })
		stale := record(testLogID, 1, 9, write(h))
		h.failWhen = func(a core.Action) core.DiskError {
			if a.Kind != core.ActDiskRead {
				return core.DiskOK
			}
			copy(h.pool.Bytes(a.Buf)[core.BlockSize:], stale)
			return core.DiskIO
		}
		seg := h.lowestFree()
		h.put(disklog.Cold, h.chunkWrite(3, 0, 1, 3))
		if h.log.Err() != nil || h.laneOpen("cold") != seg {
			t.Errorf("the cold lane is in segment %d, not %d: %v", h.laneOpen("cold"), seg, h.log.Err())
		}
	})
	for name, hold := range map[string]func(h *harness) (block1, block2 []byte){
		"a write behind a start's empty record": func(h *harness) ([]byte, []byte) {
			return record(testLogID, 1, 9, nil), record(testLogID, 2, 9, write(h))
		},
		"a write with a long header": func(h *harness) ([]byte, []byte) { return record(testLogID, 1, 9, long(h)), nil },
	} {
		t.Run("but not "+name, func(t *testing.T) {
			h := secondLookAt(t, hold)
			h.submit(disklog.Cold, h.chunkWrite(3, 0, 1, 3))
			h.run()
			if h.log.Err() == nil {
				t.Error("the log wrote over an acknowledged write")
			}
		})
	}
}

// lookNow completes the second look a round waits for, if any, before a test tells the round's writes apart.
func (h *harness) lookNow() {
	h.t.Helper()
	for len(h.pending) > 0 && h.pending[len(h.pending)-1].act.Kind == core.ActDiskRead {
		h.step(len(h.pending) - 1)
	}
}

// slotReady reports whether the whole chunk in buf goes to a slot, once the second look at the segment of the slot is done.
func (h *harness) slotReady(buf core.IOBuf) bool {
	h.log.SlotAvailable(h.pool, buf)
	h.log.OnEvent(&h.ctx, &core.Event{}, &h.out)
	h.absorb()
	h.lookNow()
	return h.log.SlotAvailable(h.pool, buf)
}

// lowestFree is the segment the log opens next.
func (h *harness) lowestFree() uint32 {
	for s := uint32(1); ; s++ {
		if u, _ := h.log.Usage(s); u.State == disklog.SegmentFree {
			return s
		}
	}
}

// secondLookAt is a disk with a checkpoint and a start, and blocks 1 and 2 of the segment it opens next as hold gives them, read as zeros by the start.
func secondLookAt(t *testing.T, hold func(h *harness) (block1, block2 []byte)) *harness {
	t.Helper()
	h := slotHarness(t, core.BlocksPerChunk, 24, testConfig(0))
	for v := range uint32(3) {
		h.put(disklog.Hot, h.chunkWrite(20+v, 0, 1, 1))
		h.checkpointAll()
	}
	h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
	seg := h.lowestFree()
	h.crashLanding()
	h.reopen()
	one, two := hold(h)
	for i, img := range [][]byte{1: one, 2: two} {
		if img != nil {
			h.disk.Put(h.geo.LBA(seg, uint32(i)), img)
		}
	}
	return h
}

func (h *harness) goesOn() {
	h.t.Helper()
	seg := h.lowestFree()
	h.put(disklog.Cold, h.chunkWrite(3, 0, 1, 3))
	if h.log.Err() != nil || h.laneOpen("cold") != seg {
		h.t.Fatalf("the cold lane is in segment %d, not %d: %v", h.laneOpen("cold"), seg, h.log.Err())
	}
	h.crashLanding()
	if res := h.recover(disklog.ModeOpen); res.err != nil || !res.holds(3) {
		h.t.Errorf("an acknowledged write is gone: %v", res)
	}
}

// A start with no lane to go on in still writes a record of its own before anything else: it waits for the second look at the segment it opens.
func TestAStartsOwnRecordWaitsForTheSecondLook(t *testing.T) {
	h := slotHarness(t, core.BlocksPerChunk, 24, testConfig(0))
	h.crashLanding()
	if h.reopen(); h.log.DurableLSN() != 1 {
		t.Errorf("the start wrote no record of its own: the log is at LSN %d", h.log.DurableLSN())
	}
}

// A log is not closed, nor its buffers given back, while a second look is in flight.
func TestALogDoesNotCloseUnderASecondLook(t *testing.T) {
	h, _ := unseenSegment(t)
	h.log.SlotAvailable(h.pool, core.NoBuf)
	h.log.OnEvent(&h.ctx, &core.Event{}, &h.out)
	h.absorb()
	if err := h.log.Close(&h.ctx, &h.out); !errors.Is(err, disklog.ErrBusy) {
		t.Fatalf("closed with a read in flight: %v", err)
	}
	h.run()
	if err := h.log.Close(&h.ctx, &h.out); err != nil {
		t.Fatal(err)
	}
}
