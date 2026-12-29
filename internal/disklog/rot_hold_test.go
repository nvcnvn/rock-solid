package disklog_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// markVouchedStart is TestASlotWriteLeavesTheMarkThatVouchesForARottedRecord's first start: 1365 kept with its chunk
// block rotted, only the headerless mark over 1366 in segment 2 vouching for it.
func markVouchedStart(t *testing.T, cfg disklog.Config) *harness {
	h := slotHarness(t, 4096, 8, cfg)
	h.twoBlockWrites(1365)
	h.submit(disklog.Hot, h.chunkWrite(1365, 0, 2, 1366))
	h.step(0)
	h.disk.StickyBad(h.geo.LBA(1, 4094), h.geo.LBA(1, 4094), sim.DamageRead)
	h.crashLanding(h.geo.LBA(2, 1), h.geo.LBA(2, 2), h.geo.LBA(2, 3))
	h.wantPrefix(h.reopen(), lsnRange(1, 1365))
	return h
}

func (h *harness) wantPrefix(res *recovered, want []uint64) {
	h.t.Helper()
	got := res.lsns()
	if len(got) < len(want) || !slices.Equal(got[:len(want)], want) {
		h.t.Fatalf("replayed %d LSNs (first %v...), want a prefix 1..%d", len(got), got[:min(3, len(got))], len(want))
	}
}

// The hold stays across starts with nothing written, costs one segment, and ends once a checkpoint
// since the restart is named; the next start holds nothing and asks for no checkpoint.
// The starts are an older release's: the first record of one now vouches for 1365, and the next start lets the mark's segment go.
func TestAHeaderlessMarksHoldEndsAfterACheckpointAndLeaksNothing(t *testing.T) {
	h := markVouchedStart(t, older(testConfig(0)))
	free := h.log.FreeSegments()
	if !h.log.Held(2) || !h.log.CheckpointDue() {
		t.Fatalf("after start 1: held %v, checkpoint due %v", h.log.Held(2), h.log.CheckpointDue())
	}
	for start := 2; start <= 5; start++ {
		h.crashLanding()
		h.wantPrefix(h.reopen(), lsnRange(1, 1365))
		if h.log.FreeSegments() != free || !h.log.Held(2) {
			t.Fatalf("start %d: free %d (was %d), held %v", start, h.log.FreeSegments(), free, h.log.Held(2))
		}
	}
	h.checkpointWhenDue()
	if h.log.CheckpointDue() {
		t.Fatal("a checkpoint is still due after the one the log asked for")
	}
	h.checkpointRuns(nil, 0)
	h.nameManifest()
	if h.log.Held(2) || !h.log.Cleanable(2) {
		t.Fatalf("after a named checkpoint: held %v cleanable %v", h.log.Held(2), h.log.Cleanable(2))
	}
	h.crashLanding()
	h.wantPrefix(h.reopen(), nil)
	if h.log.Held(2) || h.log.CheckpointDue() {
		t.Fatalf("start after the checkpoint: held %v, checkpoint due %v", h.log.Held(2), h.log.CheckpointDue())
	}
}

// After start 1 (and after a second start too), a mix of slot writes and ordinary rounds; the power goes
// with only the k-th write landing. Every next start keeps 1..1365.
func TestACrashAtEachWriteAfterTheStartKeepsTheRecordAMarkVouchesFor(t *testing.T) {
	for _, starts := range []int{1, 2} {
		for k := 0; ; k++ {
			h := markVouchedStart(t, testConfig(0))
			for range starts - 1 {
				h.crashLanding()
				h.wantPrefix(h.reopen(), lsnRange(1, 1365))
			}
			for i := range uint32(6) {
				h.submit(disklog.Hot, h.whole(30+i, 30, chunkData(30+i, 30)))
				h.submit(disklog.Hot, h.write(40+i, 40, uint64(50+i)))
			}
			writes, crashed := 0, false
			for len(h.pending) > 0 && !crashed {
				p := h.pending[0]
				h.step(0)
				if p.act.Kind != core.ActDiskWrite {
					continue
				}
				if writes == k {
					at, n := p.act.LBA, core.LBA(p.act.Len/core.BlockSize)
					h.disk.Crash(func(_ int, lba core.LBA) bool { return lba >= at && lba < at+n })
					crashed = true
				}
				writes++
			}
			if !crashed {
				if k == 0 {
					t.Fatal("no write after the start")
				}
				break
			}
			t.Run(fmt.Sprintf("starts%d/write%d", starts, k), func(t *testing.T) {
				h.t = t
				h.wantPrefix(h.reopen(), lsnRange(1, 1365))
				h.crashLanding()
				h.wantPrefix(h.reopen(), lsnRange(1, 1365))
			})
		}
	}
}
