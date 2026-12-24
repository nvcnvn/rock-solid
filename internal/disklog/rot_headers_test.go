package disklog_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

func lostLSNs(res *recovered) []uint64 {
	var l []uint64
	for _, r := range res.lostRecords {
		l = append(l, r.LSN)
	}
	return l
}

func (h *harness) wantHeaders(at map[uint64]core.LBA) {
	h.t.Helper()
	for lsn, lba := range at {
		if hdr, err := h.headerAt(lba); err != nil || hdr.Record.LSN != lsn {
			h.t.Fatalf("header at %d: %+v %v; want LSN %d", lba, hdr.Record, err, lsn)
		}
	}
}

// Three headers in a row rot, in one segment, with two durable records after them: three lost records.
func TestThreeRottedHeadersInARowAreThreeLostRecords(t *testing.T) {
	for name, at := range map[string]int{"first sector": 60, "offset": 13} {
		t.Run(name, func(t *testing.T) {
			h := formatted(t, gib, testConfig(0))
			h.twoBlockWrites(7)
			h.wantHeaders(map[uint64]core.LBA{3: 71, 4: 74, 5: 77})
			h.crashLanding()
			disklogtest.RotHeader(h.disk, 71, 60, 1)
			disklogtest.RotHeader(h.disk, 74, at, 1)
			disklogtest.RotHeader(h.disk, 77, at, 1)
			res := h.recover(disklog.ModeOpen)
			if got := res.lsns(); res.err != nil || !slices.Equal(lostLSNs(res), []uint64{3, 4, 5}) || !slices.Equal(got, []uint64{1, 2, 6, 7}) {
				t.Fatalf("recovery %v replayed %v, lost %v", res.err, got, lostLSNs(res))
			}
		})
	}
}

// The segment's first record and the one after it rot: both lost, the rest replays.
func TestRotAtASegmentsFirstRecordAndTheNextAreTwoLostRecords(t *testing.T) {
	for name, at := range map[string]int{"first sector": 60, "offset": 13} {
		t.Run(name, func(t *testing.T) {
			h := formatted(t, gib, testConfig(0))
			h.twoBlockWrites(6)
			if h.geo.SegmentBlocks != 64 {
				t.Fatalf("segment blocks %d", h.geo.SegmentBlocks)
			}
			h.wantHeaders(map[uint64]core.LBA{1: 65, 2: 68})
			h.crashLanding()
			disklogtest.RotHeader(h.disk, 65, 60, 1)
			disklogtest.RotHeader(h.disk, 68, at, 1)
			res := h.recover(disklog.ModeOpen)
			if got := res.lsns(); res.err != nil || !slices.Equal(lostLSNs(res), []uint64{1, 2}) || !slices.Equal(got, lsnRange(3, 6)) {
				t.Fatalf("recovery %v replayed %v, lost %v", res.err, got, lostLSNs(res))
			}
		})
	}
}

// The last acknowledged record's header rots, and a round in flight behind it lands only the first
// sector of its spanning header: the rotted one is lost, the torn one is a torn tail, not a second loss.
func TestATornTailBehindARottedHeaderIsNotLost(t *testing.T) {
	h := formatted(t, 4*gib, testConfig(0))
	h.twoBlockWrites(4)
	d := h.eventsOf(disklog.Durable)
	last := d[len(d)-1].LBA
	header := last + 3
	h.submit(disklog.Hot, h.blob(disklog.BlobRaftEntries, 7, 120*core.BlockSize, 5))
	h.stepWrites()
	if hdr, err := h.headerAt(header); err != nil || hdr.Record.LSN != 5 || hdr.Layout.HeaderBytes <= sim.SectorSize {
		t.Fatalf("header at %d: %+v %+v %v", header, hdr.Record, hdr.Layout, err)
	}
	h.disk.CrashSectors(func(_ int, lba core.LBA, s int) bool { return lba != header || s != 1 && s != 7 })
	disklogtest.RotHeader(h.disk, last, 60, 1)
	res := h.recover(disklog.ModeOpen)
	if got := res.lsns(); res.err != nil || !slices.Equal(lostLSNs(res), []uint64{4}) || res.durable != 4 || !slices.Equal(got, lsnRange(1, 3)) {
		t.Fatalf("recovery %v replayed %v, lost %v, durable %d; want 4 lost, 5 a torn tail", res.err, got, lostLSNs(res), res.durable)
	}
}

// A rotted header mid-segment, and past the log's end an older lap's headers at their own offsets
// (whole, rotted in the first sector, rotted in the offset) and zeros: the log ends where it did.
func TestAnOlderLapPastTheEndStillEndsTheLog(t *testing.T) {
	h := formatted(t, gib, testConfig(0))
	h.twoBlockWrites(25)
	h.wantHeaders(map[uint64]core.LBA{5: 77, 6: 80, 7: 83, 22: 129, 23: 132, 25: 138})
	h.crashLanding()
	for _, c := range []struct {
		from, to core.LBA
		at       int
	}{{77, 141, -1}, {80, 144, 60}, {83, 147, 13}, {86, 150, 13}} {
		h.disk.Put(c.to, h.read(c.from, 1))
		if c.at >= 0 {
			disklogtest.RotHeader(h.disk, c.to, c.at, 1)
		}
	}
	disklogtest.RotHeader(h.disk, 132, 60, 1)
	res := h.recover(disklog.ModeOpen)
	want := append(lsnRange(1, 22), 24, 25)
	if got := res.lsns(); res.err != nil || !slices.Equal(lostLSNs(res), []uint64{23}) || res.durable != 25 || !slices.Equal(got, want) {
		t.Fatalf("recovery %v replayed %v, lost %v, durable %d", res.err, got, lostLSNs(res), res.durable)
	}
}

// A rotted header and, behind it, a durable record's header zeroed: zeros hide no record, so two missing LSNs
// with one hole is corruption, not two lost records.
func TestZerosAfterARottedHeaderAreNoHole(t *testing.T) {
	h := formatted(t, gib, testConfig(0))
	h.twoBlockWrites(6)
	h.wantHeaders(map[uint64]core.LBA{3: 71, 4: 74})
	h.crashLanding()
	disklogtest.RotHeader(h.disk, 71, 60, 1)
	h.disk.Put(74, make([]byte, core.BlockSize))
	res := h.recover(disklog.ModeOpen)
	var ce *disklog.CorruptError
	if !errors.As(res.err, &ce) {
		t.Fatalf("recovery %v replayed %v, lost %v; want corrupt", res.err, res.lsns(), lostLSNs(res))
	}
}

// The last two acknowledged records' headers rot, end to end in one segment or each at block 1 of its own: no
// header vouches for either, each rotted in its first sector. Both are acknowledged: each must be reported lost.
func TestTheLastTwoAcknowledgedHeadersRottedAreBothLost(t *testing.T) {
	t.Run("one segment", func(t *testing.T) {
		h := formatted(t, gib, testConfig(0))
		h.twoBlockWrites(4)
		h.wantHeaders(map[uint64]core.LBA{3: 71, 4: 74})
		h.crashLanding()
		disklogtest.RotHeader(h.disk, 71, 60, 1)
		disklogtest.RotHeader(h.disk, 74, 60, 1)
		res := h.recover(disklog.ModeOpen)
		if res.err == nil && !slices.Equal(lostLSNs(res), []uint64{3, 4}) {
			t.Fatalf("recovery replayed %v, lost %v, durable %d; LSN 4 acknowledged", res.lsns(), lostLSNs(res), res.durable)
		}
	})
	t.Run("two segments", func(t *testing.T) {
		h := rotLog(t)
		rotHeader(h, 17)
		rotHeader(h, 21)
		h.crashLanding()
		res := h.recover(disklog.ModeOpen)
		if res.err == nil && !slices.Equal(lostLSNs(res), []uint64{4, 5}) {
			t.Fatalf("recovery replayed %v, lost %v, durable %d; LSN 5 acknowledged", res.lsns(), lostLSNs(res), res.durable)
		}
	})
}

// A header rots and the next record's header, in the same segment, fails its read: each is a hole that may hide a
// record, as when the two lie in different segments, so both are lost and the records after them replay.
func TestAnUnreadableHeaderAfterARottedOneIsALostRecord(t *testing.T) {
	t.Run("one segment", func(t *testing.T) {
		h := formatted(t, gib, testConfig(0))
		h.twoBlockWrites(6)
		h.wantHeaders(map[uint64]core.LBA{3: 71, 4: 74})
		h.crashLanding()
		disklogtest.RotHeader(h.disk, 71, 60, 1)
		h.disk.StickyBad(74, 74, sim.FailIO)
		res := h.recover(disklog.ModeOpen)
		if got := res.lsns(); res.err != nil || !slices.Equal(lostLSNs(res), []uint64{3, 4}) || !slices.Equal(got, []uint64{1, 2, 5, 6}) {
			t.Fatalf("recovery %v replayed %v, lost %v", res.err, got, lostLSNs(res))
		}
	})
	t.Run("two segments", func(t *testing.T) {
		h := rotLog(t)
		rotHeader(h, 9)
		h.disk.StickyBad(13, 13, sim.FailIO)
		h.crashLanding()
		res := h.recover(disklog.ModeOpen)
		if got := res.lsns(); res.err != nil || !slices.Equal(lostLSNs(res), []uint64{2, 3}) || !slices.Equal(got, []uint64{1, 4, 5}) {
			t.Fatalf("recovery %v replayed %v, lost %v", res.err, got, lostLSNs(res))
		}
	})
}
