package disklog_test

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// The shape of TestReplayKeepsARecordWhoseRotOnlyAHeaderlessRoundVouchesFor, then a second power cut before
// any round after the restart: 21 was acknowledged and its block is still bad, so the second start must keep it
// too.
func TestASecondStartKeepsARecordOnlyAHeaderlessRoundVouchedFor(t *testing.T) {
	h := formatted(t, gib, testConfig(0))
	h.twoBlockWrites(21)
	h.submit(disklog.Hot, h.chunkWrite(21, 0, 2, 22))
	h.step(0)
	h.disk.StickyBad(126, 126, sim.DamageRead)
	h.crashLanding(129, 130, 131)
	res := h.recover(disklog.ModeOpen)
	if res.err != nil {
		t.Fatal(res.err)
	}
	h.wantLSNs(res, lsnRange(1, 21))
	h.crashLanding()
	res = h.recover(disklog.ModeOpen)
	if res.err != nil {
		t.Fatalf("second start: %v", res.err)
	}
	h.wantLSNs(res, lsnRange(1, 21))
}

// A power cut as the restart flushes the mark it wrote over 22, the mark landed: the start begins again and keeps 21.
func TestAStartCutShortAfterItsMarkKeepsARecordOnlyAHeaderlessRoundVouchedFor(t *testing.T) {
	h := formatted(t, gib, testConfig(0))
	h.twoBlockWrites(21)
	h.submit(disklog.Hot, h.chunkWrite(21, 0, 2, 22))
	h.step(0)
	h.disk.StickyBad(126, 126, sim.DamageRead)
	h.crashLanding(129, 130, 131)
	wrote, crashed := false, false
	res := h.recoverCrashing(disklog.ModeOpen, func(a core.Action) bool {
		if a.Kind == core.ActDiskWrite && a.LBA == 129 {
			wrote = true
		}
		if crashed || !wrote || a.Kind != core.ActDiskFsync {
			return false
		}
		crashed = true
		h.disk.Crash(func(int, core.LBA) bool { return true })
		return true
	})
	if !crashed {
		t.Fatal("no flush after the mark")
	}
	if res.err != nil {
		t.Fatal(res.err)
	}
	h.wantLSNs(res, lsnRange(1, 21))
}

// After the start that keeps the record, a slot write's chunk data lands and its record does not: the data may not
// overwrite the mark that alone vouches for the record (a segment the start freed), until a checkpoint names it.
func TestASlotWriteLeavesTheMarkThatVouchesForARottedRecord(t *testing.T) {
	h := slotHarness(t, 4096, 8, testConfig(0))
	h.twoBlockWrites(1365)
	h.submit(disklog.Hot, h.chunkWrite(1365, 0, 2, 1366))
	h.step(0)
	h.disk.StickyBad(h.geo.LBA(1, 4094), h.geo.LBA(1, 4094), sim.DamageRead)
	h.crashLanding(h.geo.LBA(2, 1), h.geo.LBA(2, 2), h.geo.LBA(2, 3))
	h.wantLSNs(h.reopen(), lsnRange(1, 1365))
	h.submit(disklog.Hot, h.whole(30, 30, chunkData(30, 30)))
	data := slices.IndexFunc(h.pending, func(p pendingIO) bool { return p.act.Len == core.ChunkSize })
	if data < 0 {
		t.Fatalf("no slot write in %v", h.trace)
	}
	at := h.pending[data].act.LBA
	h.step(data)
	h.disk.Crash(func(_ int, lba core.LBA) bool { return lba >= at && lba < at+core.BlocksPerChunk })
	h.wantLSNs(h.reopen(), lsnRange(1, 1365))
}
