package disklog_test

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A pool of RecoveryBytes recovers a log whose last record, which no header vouches for, writes
// a whole chunk to a slot: recovery checks that slot through a window past every lane's, as
// large as a chunk.
func TestAPoolOfRecoveryBytesChecksTheLastRecordsSlot(t *testing.T) {
	h := slotHarness(t, 4096, 8, testConfig(0))
	h.put(disklog.Hot, h.write(1, 1, 1))
	h.put(disklog.Cold, h.blob(disklog.BlobRaftEntries, 5, 10, 2))
	h.put(disklog.Hot, h.whole(3, 3, chunkData(3, 3)))
	h.crashLanding()
	h.poolBytes = int(disklog.RecoveryBytes(h.cfg))
	if res := h.recover(disklog.ModeOpen); res.err != nil {
		t.Fatalf("a pool of the %d bytes RecoveryBytes names: %v", h.poolBytes, res.err)
	}
}

// A pool of RecoveryBytes recovers a log whose every window-taking lane holds a record and one of
// whose replay windows fails its read: replay reads that window again a block at a time, as it
// does in a larger pool.
func TestAPoolOfRecoveryBytesRereadsAFailedWindow(t *testing.T) {
	h := formatted(t, gib, mergeConfig(1))
	tw := h.submit(disklog.Hot, h.write(0, 1, 1))
	h.run()
	at := h.durableOf(tw)
	h.submitCopy(h.copyItem(0, 1, at.LBA+1, 2))
	h.put(disklog.Cold, h.blob(disklog.BlobRaftEntries, 5, 10, 3))
	h.putMerge(1, runOwner, 100, 4)
	h.checkpointRuns(nil, 1)
	h.close()
	bad := at.LBA + core.LBA(at.HeaderBlocks)
	h.disk.StickyBad(bad, bad, sim.FailIO)
	big := h.recover(disklog.ModeOpen)
	if big.err != nil {
		t.Fatalf("recovery in a 64 MiB pool: %v", big.err)
	}
	h.close()
	h.poolBytes = int(disklog.RecoveryBytes(h.cfg))
	if res := h.recover(disklog.ModeOpen); res.err != nil {
		t.Fatalf("a pool of the %d bytes RecoveryBytes names: %v", h.poolBytes, res.err)
	}
}

// A pool of RecoveryBytes recovers a log whose every lane holds a record and whose last record
// writes a whole chunk to a slot: recovery takes every window RecoveryBytes counts, the slot
// check's too, each with its one-block buffer, so the sum has no slack here to hide a term in.
func TestAPoolOfRecoveryBytesRecoversWithEveryWindowTaken(t *testing.T) {
	h := slotHarness(t, 4096, 16, mergeConfig(1))
	tw := h.submit(disklog.Hot, h.write(0, 1, 1))
	h.run()
	h.submitCopy(h.copyItem(0, 1, h.durableOf(tw).LBA+1, 2))
	h.put(disklog.Cold, h.blob(disklog.BlobRaftEntries, 5, 10, 3))
	h.putMerge(1, runOwner, 100, 4)
	h.checkpointRuns(nil, 1)
	h.put(disklog.Hot, h.whole(3, 3, chunkData(3, 3)))
	h.crashLanding()
	h.poolBytes = int(disklog.RecoveryBytes(h.cfg))
	if res := h.recover(disklog.ModeOpen); res.err != nil {
		t.Fatalf("a pool of the %d bytes RecoveryBytes names: %v", h.poolBytes, res.err)
	}
}
