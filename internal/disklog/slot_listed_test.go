package disklog_test

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
)

// The manifest still lists as a slot segment one freed, TRIMmed and opened again for records since: one
// bit of its header rots, and no other lane wrote a round after. The first record names its LSN, the
// later ones name it durable, so the rounds are reported as corruption, not dropped.
func TestAListedSlotSegmentOpenedAgainKeepsItsRoundsOrIsCorruption(t *testing.T) {
	h := slotHarness(t, 4096, 8, testConfig(0))
	h.submit(disklog.Hot, h.write(1, 1, 1))
	h.submit(disklog.Hot, h.whole(2, 1, chunkData(2, 1)))
	h.run()
	h.checkpointRuns(nil, 0)
	h.nameManifest()
	if err := h.log.FreeSlot(h.geo.SlotLBA(2, 0), &h.out); err != nil {
		t.Fatal(err)
	}
	h.absorb()
	h.submit(disklog.Hot, h.write(3, 1, 3))
	h.run()
	for i := range uint32(40) {
		h.submit(disklog.Cold, h.write(7+i, 1, 7))
		h.run()
	}
	if hd := h.segmentHeader(2); hd.Stream != disklog.Cold {
		t.Fatalf("segment 2 was not opened again: %+v", hd)
	}
	acked := h.acked()
	disklogtest.RotHeader(h.disk, h.geo.LBA(2, 0), 24, 0x10)
	h.crashLanding()
	if res := h.recover(disklog.ModeOpen); res.err == nil && res.durable < acked {
		t.Fatalf("opened at LSN %d of %d acknowledged, reporting LSN %d dropped under no header", res.durable, acked, res.headerless)
	}
}

// A plain power cut in that state, landing the record that opens the segment and not its header, loses
// nothing acknowledged: the log opens, again and again, reading that one segment in full, once.
func TestAListedSlotSegmentOpenedByARoundInFlightOpens(t *testing.T) {
	h := slotHarness(t, 4096, 8, testConfig(0))
	h.submit(disklog.Hot, h.write(1, 1, 1))
	h.submit(disklog.Hot, h.whole(2, 1, chunkData(2, 1)))
	h.run()
	h.checkpointRuns(nil, 0)
	h.nameManifest()
	if err := h.log.FreeSlot(h.geo.SlotLBA(2, 0), &h.out); err != nil {
		t.Fatal(err)
	}
	h.absorb()
	h.submit(disklog.Hot, h.write(3, 1, 3))
	h.run()
	acked := h.acked()
	h.reopenSlotSegment()
	h.crashLanding(h.geo.LBA(2, 1), h.geo.LBA(2, 2))
	for i, want := range []uint64{2 + 2 + 4095, 2 + 2} {
		res := h.recover(disklog.ModeOpen)
		if res.err != nil || res.durable != acked {
			t.Fatalf("recovery %d: LSN %d, %v; want LSN %d, the last acknowledged", i, res.durable, res.err, acked)
		}
		if n := h.readsIn(res.trace, 2); n != want {
			t.Fatalf("recovery %d read %d blocks of segment 2, want %d", i, n, want)
		}
	}
}

// A drive that drops the write of a reopened segment's header leaves the header of its earlier use
// over the acknowledged rounds written since: they are corruption, not one round in flight.
func TestRoundsUnderAnEarlierUsesHeaderAreCorruption(t *testing.T) {
	h, n := freedSegment(t, true)
	old, seq := h.block0(1), h.segmentSeq(1)
	h.drive(n, func() bool { return h.segmentSeq(1) != seq })
	for i := range uint32(3) {
		h.submit(disklog.Hot, h.chunkWrite(i, 0, 1, uint64(9000+i)))
		h.run()
	}
	h.disk.Put(h.geo.LBA(1, 0), old)
	h.crashLanding()
	if res := h.recover(disklog.ModeOpen); res.err == nil {
		t.Fatalf("opened at LSN %d with no error, reporting LSN %d dropped under no header", res.durable, res.headerless)
	}
}

// A crash cuts the recovery that drops a round under no header short, before any of its actions, its
// writes landing: the recovery after it still reports the round.
func TestARecoveryCutShortStillReportsARoundDroppedUnderNoHeader(t *testing.T) {
	for cut := 1; ; cut++ {
		h := slotHarness(t, 4096, 8, testConfig(0))
		h.submit(disklog.Hot, h.write(1, 1, 1))
		h.run()
		h.submit(disklog.Cold, h.write(7, 1, 7))
		h.run()
		h.disk.Put(h.geo.LBA(2, 0), chunkData(9, 1)[:core.BlockSize])
		h.crashLanding()
		n := 0
		res := h.recoverCrashing(disklog.ModeOpen, func(core.Action) bool {
			if n++; n == cut {
				h.disk.Crash(func(int, core.LBA) bool { return true })
			}
			return n == cut
		})
		if n < cut {
			return
		}
		if res.err == nil && res.durable == 1 && res.headerless == 0 {
			t.Errorf("recovery cut before action %d: the acknowledged round is gone and no recovery says so", cut)
		}
	}
}

// An earlier start marked a torn round in doubt at block 1, and the lane went on behind the mark: the segment's
// header is then lost over that acknowledged round. Recovery drops the round under no header and marks it, and a
// start after one cut short at any point still names the round, though its mark is not at block 1. The doubt mark
// at block 1 stays one.
// Behind the first record of a start, the round is proven, and the disk refused.
func TestARoundDroppedUnderNoHeaderBehindADoubtMarkIsReportedAfterARecoveryCutShort(t *testing.T) {
	for cut := 1; ; cut++ {
		h := slotHarness(t, 4096, 8, older(testConfig(0)))
		h.submit(disklog.Hot, h.write(1, 2, 1))
		h.stepWrites()
		h.crashLanding(h.geo.LBA(1, 0), h.geo.LBA(1, 1))
		if res := h.reopen(); res.durable != 0 || len(res.doubted) != 1 {
			t.Fatalf("the torn round: opened at LSN %d with %d writes in doubt; want 0 and 1", res.durable, len(res.doubted))
		}
		h.submit(disklog.Hot, h.write(2, 1, 2))
		h.run()
		if acked, rec := h.acked(), h.geo.LBA(1, 4); acked != 1 || bytes.Equal(h.read(rec, 1), make([]byte, core.BlockSize)) {
			t.Fatalf("acknowledged LSN %d, block %d empty; want LSN 1 there, behind the mark", acked, rec)
		}
		h.disk.Put(h.geo.LBA(1, 0), make([]byte, core.BlockSize))
		h.crashLanding()
		n := 0
		res := h.recoverCrashing(disklog.ModeOpen, func(core.Action) bool {
			if n++; n == cut {
				h.disk.Crash(func(int, core.LBA) bool { return true })
			}
			return n == cut
		})
		if res.err != nil || res.durable != 0 || res.headerless != 1 {
			t.Fatalf("recovery cut before action %d: opened at LSN %d, %v, reporting LSN %d dropped under no header; want 0 and 1", cut, res.durable, res.err, res.headerless)
		}
		if n < cut {
			if b := h.read(h.geo.LBA(1, 1), 1); !bytes.HasPrefix(b, []byte("RSRD")) {
				t.Fatalf("the doubt mark at block 1 became %q", b[:4])
			}
			return
		}
	}
}
