package disklog_test

import (
	"bytes"
	"encoding/binary"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// outrankedDisk is a log whose newest acknowledged write, of chunk 5, opened a segment of the cold lane. One start got zeros for that segment's first two
// blocks and opened without the write, which gave its LSN, lsn, to the start's own record; since writes followed. The blocks at at read well again.
func outrankedDisk(t *testing.T, since int) (h *harness, at core.LBA, lsn uint64) {
	h = slotHarness(t, core.BlocksPerChunk, 24, testConfig(0))
	h.byLog = true
	h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
	h.checkpointAll()
	h.put(disklog.Cold, h.chunkWrite(5, 0, 1, 5))
	at, lsn = h.geo.LBA(h.laneOpen("cold"), 0), h.acked()
	h.crashLanding()
	h.wrong = map[core.LBA][]byte{at: make([]byte, core.BlockSize), at + 1: make([]byte, core.BlockSize)}
	if one := h.recover(disklog.ModeOpen); one.err != nil || one.holds(5) || h.acked() != lsn {
		t.Fatalf("setup: %v, at LSN %d, want %d", one, h.acked(), lsn)
	}
	for v := range since {
		h.put(disklog.Hot, h.chunkWrite(uint32(20+v), 0, 1, 9))
	}
	h.crashLanding()
	clear(h.wrong)
	return h, at, lsn
}

// wantOutranked wants res to open with record lsn lost and the log's own record of that LSN, and the writes since, replayed.
func (h *harness) wantOutranked(res *recovered, lsn uint64, since int) {
	h.t.Helper()
	if res.err != nil || !slices.Equal(lsnsOf(res.outranked), []uint64{lsn}) || len(res.outranked[0].Entries) != 1 || res.holds(5) {
		h.t.Fatalf("%v, outranked %v; want %d lost, with what it held", res, res.outranked, lsn)
	}
	for v := range since {
		if !res.holds(uint32(20 + v)) {
			h.t.Fatalf("write %d since is gone: %v", v, res)
		}
	}
	if i := slices.IndexFunc(res.raw, func(ev disklog.Event) bool { return ev.LSN == lsn }); i < 0 || len(res.raw[i].Entries) != 0 {
		h.t.Fatalf("the log's own record %d is not replayed: %v", lsn, res)
	}
}

// Every start names such a record until a checkpoint has passed it, wherever the power cuts one off. Its owner is told only then of no loss, and the
// segment is free again.
func TestAnOutrankedRecordIsNamedUntilACheckpointPassesIt(t *testing.T) {
	t.Parallel()
	for since := range 3 {
		h, at, lsn := outrankedDisk(t, since)
		was := h.read(at, 2)
		for n, cut := 0, true; cut; n++ {
			for _, lands := range []bool{true, false} {
				left := n
				var res *recovered
				res, cut = h.recoverOnce(disklog.ModeOpen, func(a core.Action) bool {
					if a.Kind == core.ActDiskRead {
						return false
					}
					left--
					return left < 0
				})
				if !cut {
					h.wantOutranked(res, lsn, since)
				}
				h.disk.CrashSectors(func(int, core.LBA, int) bool { return lands })
			}
		}
		h.wantOutranked(h.recover(disklog.ModeOpen), lsn, since)
		h.put(disklog.Cold, h.chunkWrite(30, 0, 1, 9))
		h.put(disklog.Hot, h.chunkWrite(31, 0, 1, 9))
		if !bytes.Equal(was, h.read(at, 2)) {
			t.Fatal("the record was written over before a checkpoint")
		}
		h.crashLanding()
		if res := h.recover(disklog.ModeOpen); !res.holds(30) || !res.holds(31) {
			t.Fatalf("a write is gone: %v", res)
		} else {
			h.wantOutranked(res, lsn, since)
		}
		if since > 0 {
			h.checkpointAt(lsn - 1) // lists the segment as in use, which the next, an edit, has to take back
			h.put(disklog.Hot, h.chunkWrite(33, 0, 1, 9))
			h.crashLanding()
			h.wantOutranked(h.recover(disklog.ModeOpen), lsn, since)
		}
		h.checkpointAll()
		h.put(disklog.Cold, h.chunkWrite(32, 0, 1, 9))
		for range 2 {
			h.crashLanding()
			res := h.recover(disklog.ModeOpen)
			if u, _ := h.log.Usage(uint32(at / core.LBA(h.geo.SegmentBlocks))); res.err != nil || len(res.outranked) > 0 || !res.holds(32) || u.State != disklog.SegmentFree {
				t.Fatalf("past a checkpoint: %v, outranked %v, the segment %+v", res, res.outranked, u)
			}
		}
	}
}

// The start that did not see the record may open a segment for its own, of the same lane and the same LSN. The two are no corruption: the log goes on
// behind the start's record, and the other is lost.
func TestARecordInFrontOfAStartsOwnOfItsLSNIsOutranked(t *testing.T) {
	t.Parallel()
	h := slotHarness(t, 64, 24, testConfig(0))
	h.byLog = true
	h.put(disklog.Hot, h.chunkWrite(1, 0, 62, 1)) // fills its segment
	h.put(disklog.Hot, h.chunkWrite(5, 0, 1, 5))
	at, lsn := h.geo.LBA(h.laneOpen("hot"), 0), h.acked()
	was := h.read(at, 3)
	h.crashLanding()
	h.wrong = map[core.LBA][]byte{at: make([]byte, core.BlockSize), at + 1: make([]byte, core.BlockSize)}
	if one := h.recover(disklog.ModeOpen); one.err != nil || h.geo.LBA(h.laneOpen("hot"), 0) != at || h.acked() != lsn {
		t.Fatalf("setup: %v, the lane goes on in segment %d", one, h.laneOpen("hot"))
	}
	h.put(disklog.Hot, h.chunkWrite(20, 0, 1, 9))
	h.crashLanding()
	clear(h.wrong)
	// The start took the same segment, the lowest one free. Had it been another, the record would lie in front.
	const other = 20
	binary.LittleEndian.PutUint32(was[40:], other)
	disklog.FixSegmentCRC(was)
	copy(was[core.BlockSize-512:core.BlockSize], was[:512])
	h.disk.Put(h.geo.LBA(other, 0), was)
	h.wantOutranked(h.recover(disklog.ModeOpen), lsn, 1)
}

// An outranked record lies behind one of the log's own in its segment: the start that misread it wrote zeros there, which the drive lost. The checkpoint
// that passes it leaves the segment in use, for the log's own.
func TestAnOutrankedRecordLeavesItsSegmentToTheLogsOwn(t *testing.T) {
	t.Parallel()
	h := slotHarness(t, core.BlocksPerChunk, 24, testConfig(0))
	h.byLog = true
	h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
	h.put(disklog.Cold, h.chunkWrite(2, 0, 1, 2))
	h.put(disklog.Cold, h.chunkWrite(5, 0, 1, 5))
	evs, lsn := h.eventsOf(disklog.Durable), h.acked()
	at := evs[len(evs)-1].LBA
	was := h.read(at, 1)
	seg := uint32(at / core.LBA(h.geo.SegmentBlocks))
	h.crashLanding()
	h.wrong = map[core.LBA][]byte{at: make([]byte, core.BlockSize)}
	if one := h.recover(disklog.ModeOpen); one.err != nil || one.holds(5) || h.acked() != lsn {
		t.Fatalf("setup: %v, at LSN %d, want %d", one, h.acked(), lsn)
	}
	h.crashLanding()
	clear(h.wrong)
	h.disk.Put(at, was)
	h.wantOutranked(h.recover(disklog.ModeOpen), lsn, 0)
	h.checkpointAll()
	h.put(disklog.Hot, h.chunkWrite(20, 0, 1, 9)) // names the manifest
	h.crashLanding()
	res := h.recover(disklog.ModeOpen)
	if u, _ := h.log.Usage(seg); res.err != nil || len(res.outranked) > 0 || u.State != disklog.SegmentUsed || u.Live == 0 {
		t.Fatalf("%v, outranked %v, the segment %+v; want it in use", res, res.outranked, u)
	}
}

// Two rounds were in flight together, and one start saw neither; the drive lost its zeros over them. The log ends before the second, which is lost: each
// start names it, and the first too, unless the start's own record lies over it.
func TestAnOutrankedRecordPastTheEndOfTheLogStays(t *testing.T) {
	t.Parallel()
	for _, over := range []bool{false, true} {
		cfg := testConfig(0)
		cfg.CommitDepth = 2
		h := slotHarness(t, core.BlocksPerChunk, 24, cfg)
		h.byLog = true
		h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
		h.put(disklog.Cold, h.chunkWrite(2, 0, 1, 2))
		first := h.acked() + 1
		lane, want := disklog.Cold, []uint64{first, first + 1}
		if over {
			lane, want = disklog.Hot, want[1:]
		}
		h.submit(lane, h.chunkWrite(5, 0, 1, 5))
		h.submit(lane, h.chunkWrite(6, 0, 1, 6))
		h.run()
		evs := h.eventsOf(disklog.Durable)
		h.crashLanding()
		h.wrong = map[core.LBA][]byte{}
		was := map[uint64][]byte{}
		for _, ev := range evs[len(evs)-2:] {
			h.wrong[ev.LBA], was[ev.LSN] = make([]byte, core.BlockSize), h.read(ev.LBA, 1)
		}
		if one := h.recover(disklog.ModeOpen); one.err != nil || one.holds(5) || one.holds(6) || h.acked() != first {
			t.Fatalf("over %v: setup: %v, at LSN %d, want %d", over, one, h.acked(), first)
		}
		h.crashLanding()
		clear(h.wrong)
		for _, ev := range evs[len(evs)-2:] {
			if slices.Contains(want, ev.LSN) {
				h.disk.Put(ev.LBA, was[ev.LSN])
			}
		}
		h.unbegun = true
		for start := range 3 {
			if res := h.recover(disklog.ModeOpen); res.err != nil || !slices.Equal(lsnsOf(res.outranked), want) {
				t.Fatalf("over %v, start %d: %v, outranked %v, want %v", over, start, res, res.outranked, want)
			}
			h.crashLanding()
		}
	}
}

// The lane went on in front of an outranked record no start has seen yet, and a checkpoint passed its LSN. The start that then finds it tells of no loss:
// the index holds what the log said since.
func TestAnOutrankedRecordACheckpointPassedUnseenIsNoLoss(t *testing.T) {
	t.Parallel()
	cfg := testConfig(0)
	cfg.CommitDepth = 2
	h := slotHarness(t, core.BlocksPerChunk, 24, cfg)
	h.byLog = true
	h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
	h.submit(disklog.Hot, h.chunkWrite(5, 0, 2, 5))
	h.submit(disklog.Hot, h.chunkWrite(6, 0, 1, 6))
	h.run()
	evs := h.eventsOf(disklog.Durable)
	first, second := evs[len(evs)-2], evs[len(evs)-1]
	was := h.read(second.LBA, 1)
	h.crashLanding()
	h.wrong = map[core.LBA][]byte{first.LBA: make([]byte, core.BlockSize), second.LBA: make([]byte, core.BlockSize)}
	if one := h.recover(disklog.ModeOpen); one.err != nil || h.acked() != first.LSN {
		t.Fatalf("setup: %v, at LSN %d, want %d", one, h.acked(), first.LSN)
	}
	h.put(disklog.Cold, h.chunkWrite(20, 0, 1, 9)) // has the LSN of the second
	h.checkpointAll()
	h.put(disklog.Cold, h.chunkWrite(21, 0, 1, 9)) // names the manifest
	h.put(disklog.Hot, h.chunkWrite(22, 0, 1, 9))
	if evs := h.eventsOf(disklog.Durable); evs[len(evs)-1].LBA+2 != second.LBA {
		t.Fatalf("setup: the lane went on at %d, not right in front of %d", evs[len(evs)-1].LBA, second.LBA)
	}
	h.crashLanding()
	clear(h.wrong)
	h.disk.Put(second.LBA, was)
	if res := h.recover(disklog.ModeOpen); res.err != nil || !res.holds(21) || !res.holds(22) || len(res.outranked) > 0 {
		t.Fatalf("%v, outranked %v; want the writes since the checkpoint, and no loss", res, res.outranked)
	}
}

// Past a checkpoint the segment of an outranked record is freed and opened again, in the same run. A later checkpoint lists it with what it holds now.
func TestTheSegmentOfAnOutrankedRecordIsListedOnceUsedAgain(t *testing.T) {
	t.Parallel()
	h, at, lsn := outrankedDisk(t, 0)
	seg := uint32(at / core.LBA(h.geo.SegmentBlocks))
	h.wantOutranked(h.recover(disklog.ModeOpen), lsn, 0)
	v := uint32(20)
	for ; h.laneOpen("hot") != seg; v++ {
		if v == 40 {
			t.Fatalf("setup: the hot lane never opened segment %d", seg)
		}
		h.checkpointAll()
		h.put(disklog.Hot, h.chunkWrite(v, 0, 1, 9)) // opens a segment, which names the manifest
		if h.log.Cleanable(seg) {
			if err := h.log.Free(&h.ctx, seg, &h.out); err != nil {
				t.Fatal(err)
			}
		}
	}
	h.checkpointAll()
	h.put(disklog.Cold, h.chunkWrite(v, 0, 1, 9))
	h.crashLanding()
	res := h.recover(disklog.ModeOpen)
	if !slices.ContainsFunc(res.loaded.Segments, func(u disklog.SegmentUsage) bool { return u.Segment == seg && u.State == disklog.SegmentUsed }) {
		t.Fatalf("%v: segment %d, open for the hot lane, is not in the table %+v", res, seg, res.loaded.Segments)
	}
}
