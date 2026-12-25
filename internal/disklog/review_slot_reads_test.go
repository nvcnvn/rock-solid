package disklog_test

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// commit_depth 2. LSN 3 writes a chunk slot and is kept on the word of LSN 6's header; every block of the slot but its first two fails its read, as a bad
// range of a drive does, which may take seconds for each. One failed read says that the slot is bad, so a start needs few of them.
func TestReviewAStartDoesNotReadEveryBadBlockOfASlot(t *testing.T) {
	cfg := testConfig(0)
	cfg.CommitDepth = 2
	h := slotHarness(t, 2048, 12, cfg)
	for i := range uint32(2) {
		h.put(disklog.Hot, h.chunkWrite(i, 0, 1, uint64(i+1)))
	}
	slot := core.LBA(0)
	h.submit(disklog.Hot, h.whole(3, 3, chunkData(3, 3)))
	for _, p := range h.pending {
		if p.act.Kind == core.ActDiskWrite && isSlotWrite(p.act) {
			slot = p.act.LBA
		}
	}
	h.submit(disklog.Hot, h.chunkWrite(4, 0, 1, 4))
	h.run()
	h.submit(disklog.Hot, h.chunkWrite(5, 0, 1, 5))
	n := len(h.pending)
	h.submit(disklog.Hot, h.chunkWrite(6, 0, 1, 6))
	six := h.pending[n].act.LBA
	h.stepWrites()
	h.disk.Crash(func(_ int, lba core.LBA) bool { return lba >= six })
	h.disk.StickyBad(slot+2, slot+core.BlocksPerChunk-1, sim.FailIO)
	failed := 0
	h.disk.Inject(sim.Fault{Effect: sim.FailIO, When: func(op sim.DiskOp, _ *core.Rand) bool {
		if op.Kind == core.ActDiskRead && op.LBA < slot+core.BlocksPerChunk && op.LBA+core.LBA(op.Blocks) > slot+2 {
			failed++
		}
		return false
	}})
	res := h.recover(disklog.ModeOpen)
	if res.err != nil || res.durable != 4 {
		t.Fatalf("%v, durable %d", res.err, res.durable)
	}
	if failed > 20 {
		t.Fatalf("a start made %d reads of the bad slot, each of which fails", failed)
	}
}
