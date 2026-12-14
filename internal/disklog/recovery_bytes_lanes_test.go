package disklog_test

import (
	"errors"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// A log written with two merge workers and recovered with settings naming one: replay counts every
// lane the disk holds, the second worker's too, and refuses a pool short of what they take, naming
// both sizes, rather than failing at the lane whose window no longer fits.
func TestRecoveryCountsTheLanesALogOfMoreMergeWorkersHolds(t *testing.T) {
	h := formatted(t, gib, mergeConfig(2))
	tw := h.submit(disklog.Hot, h.write(0, 1, 1))
	h.run()
	h.submitCopy(h.copyItem(0, 1, h.durableOf(tw).LBA+1, 2))
	h.put(disklog.Cold, h.blob(disklog.BlobRaftEntries, 5, 10, 3))
	h.putMerge(1, runOwner, 100, 4)
	h.putMerge(2, runOwner, 101, 5)
	h.checkpointRuns(nil, 1)
	h.close()
	h.cfg = mergeConfig(1)
	need := int(disklog.RecoveryBytes(mergeConfig(2)))
	h.poolBytes = need - core.BlockSize
	if res := h.recover(disklog.ModeOpen); !errors.Is(res.err, disklog.ErrPoolTooSmall) || h.pool.Live() != 0 {
		t.Fatalf("a pool a block short of the %d bytes seven lanes take: %v, %d buffers left", need, res.err, h.pool.Live())
	}
	h.poolBytes = need
	h.reopen()
}
