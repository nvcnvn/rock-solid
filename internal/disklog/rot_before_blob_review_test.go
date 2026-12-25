package disklog_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// The header of LSN 3, acknowledged, rots. Behind it two rounds are in flight when the power goes: LSN 4, a Raft round,
// lands its header and not its data, and LSN 5 lands whole. One rotted sector and one power cut leave the disk open.
func TestATornRaftRoundBehindALostRecordLeavesTheDiskOpen(t *testing.T) {
	for _, rot := range []bool{false, true} {
		t.Run(fmt.Sprintf("LSN 3 rotted %v", rot), func(t *testing.T) {
			cfg := testConfig(0)
			cfg.CommitDepth = 2
			h := slotHarness(t, 1024, 8, cfg)
			for i := range uint32(3) {
				h.put(disklog.Hot, h.chunkWrite(i, 0, 1, uint64(i+1)))
			}
			last := h.lastHeader()
			h.submit(disklog.Hot, h.blob(disklog.BlobRaftEntries, 9, 600, 4))
			four := h.pending[slices.IndexFunc(h.pending, func(p pendingIO) bool { return p.act.Kind == core.ActDiskWrite })].act.LBA
			h.submit(disklog.Hot, h.chunkWrite(9, 0, 1, 9))
			h.stepWrites()
			h.disk.Crash(func(_ int, lba core.LBA) bool { return lba != four+1 })
			if rot {
				rotHeader(h, last)
			}
			if res := h.recover(disklog.ModeOpen); res.err != nil {
				t.Fatalf("the disk is refused: %v", res.err)
			}
		})
	}
}

// LSN 2's header fails its read and a block of LSN 3's data rots; both were acknowledged, nothing was in flight and no
// power cut tore a write. Every start opens the disk, reports LSN 2 lost and holds LSN 3's write or has it in doubt.
func TestARottedLastWriteBehindALostRecordOpensAtEveryStart(t *testing.T) {
	h := slotHarness(t, 1024, 8, testConfig(0))
	for i := range uint32(2) {
		h.put(disklog.Hot, h.chunkWrite(i, 0, 1, uint64(i+1)))
	}
	two := h.lastHeader()
	h.put(disklog.Hot, h.chunkWrite(2, 0, 1, 3))
	h.disk.FlipBit(h.lastHeader()+1, 7, 1)
	h.crashLanding()
	h.disk.StickyBad(two, two, sim.FailIO)
	for start := 1; start <= 3; start++ {
		res := h.recover(disklog.ModeOpen)
		if res.err != nil || !slices.Equal(lostLSNs(res), []uint64{2}) || !slices.Contains(res.lsns(), 3) && len(res.doubted) != 1 {
			t.Fatalf("start %d: %v, replayed %v, lost %v, doubted %v", start, res.err, res.lsns(), lostLSNs(res), res.doubted)
		}
		h.crashLanding()
	}
}

// At commit_depth 2, LSN 4, a Raft round, and LSN 5, a chunk write, go out together and are both acknowledged. A block of
// LSN 4's data rots, so a start drops both: it erases LSN 4's header and marks LSN 5's in doubt. The power goes before
// that start flushes, and the erasure lands without the mark. The next start still has LSN 5's write in doubt.
func TestAnAcknowledgedWriteBehindARottedRaftRoundStaysInDoubtOverACut(t *testing.T) {
	cfg := testConfig(0)
	cfg.CommitDepth = 2
	h := slotHarness(t, 1024, 8, cfg)
	for i := range uint32(3) {
		h.put(disklog.Hot, h.chunkWrite(i, 0, 1, uint64(i+1)))
	}
	h.submit(disklog.Hot, h.blob(disklog.BlobRaftEntries, 9, 600, 4))
	four := h.pending[slices.IndexFunc(h.pending, func(p pendingIO) bool { return p.act.Kind == core.ActDiskWrite })].act.LBA
	h.submit(disklog.Hot, h.chunkWrite(9, 0, 1, 9))
	h.run()
	if got := h.log.DurableLSN(); got != 5 {
		t.Fatalf("durable up to %d, want both rounds acknowledged", got)
	}
	h.crashLanding()
	h.disk.FlipBit(four+1, 7, 1)
	inDoubt := func(res *recovered) bool {
		return res.err == nil && slices.ContainsFunc(res.doubted, func(e disklog.Entry) bool { return e.Chunk == chunkOf(9) })
	}
	wrote := false
	if _, crashed := h.recoverOnce(disklog.ModeOpen, func(a core.Action) bool {
		if wrote && a.Kind == core.ActDiskFsync {
			h.crashLanding(four)
			return true
		}
		wrote = wrote || a.Kind == core.ActDiskWrite
		return false
	}); !crashed {
		t.Fatal("the first start wrote nothing")
	}
	if res := h.recover(disklog.ModeOpen); !inDoubt(res) && !slices.Contains(res.lsns(), 5) {
		t.Fatalf("%v, replayed %v up to %d, lost %v, doubted %v: LSN 5's acknowledged write is gone without a word", res.err, res.lsns(), res.durable, lostLSNs(res), res.doubted)
	}
}
