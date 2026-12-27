package chunkstore

import (
	"errors"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// A start finds a record that the index refuses, here one of a pool the index keeps for itself, and after it, read in the same go, a write and the log's
// end. The store fails its start and serves nothing: it would answer for its chunks without that record.
func TestAStartThatRefusesARecordServesNothing(t *testing.T) {
	t.Parallel()
	h := newHarness(t, testConfig())
	h.inv.Off(invReplay)
	h.sync(h.write(chunkC, 0, fill(core.BlockSize, 1), 0))
	if _, err := h.s.log.Submit(&h.ctx, disklog.Hot, disklog.Item{Entry: disklog.PunchEntry(RecordPool, chunkC, 1, 0, 1)}, &h.s.lout); err != nil {
		t.Fatal(err)
	}
	h.take()
	h.settle()
	h.sync(h.write(chunkC, 0, fill(core.BlockSize, 2), 0))
	h.disk.Crash(func(int, core.LBA) bool { return false })
	if serving := h.reopen(disklog.ModeOpen); serving || !errors.Is(h.s.Err(), ErrReservedPool) {
		t.Fatalf("the disk serves %v with %v, want a failed start with %v", serving, h.s.Err(), ErrReservedPool)
	}
}
