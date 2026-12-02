package chunkstore

import (
	"errors"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// A read of a block whose record header the store kept issues one disk read, its data, and still
// checks the block against the header's checksum.
func TestAReadOfAKeptHeadersBlockIssuesOneDiskRead(t *testing.T) {
	t.Parallel()
	cfg := testConfig()
	cfg.HeaderCache = 8
	h := newHarness(t, cfg)
	h.sync(h.write(chunkC, 0, fill(core.BlockSize, 0x11), 0))
	reads := 0
	h.onStep = func(_ int, a *core.Action) {
		if a.Kind == core.ActDiskRead {
			reads++
		}
	}
	for want := range []int{2, 1} {
		reads = 0
		h.sync(h.read(chunkC, 0, core.BlockSize))
		if want = 2 - want; reads != want {
			t.Fatalf("a read issued %d disk reads, want %d", reads, want)
		}
	}
	h.inv.Off(invReads)
	h.disk.FlipBit(liveLBA(t, h, chunkC, 0), 3000, 0x10)
	id := h.read(chunkC, 0, core.BlockSize)
	h.settle()
	if err := h.reply(id).Err; !errors.Is(err, disklog.ErrBadChecksum) {
		t.Fatalf("a read of a rotted block with its header kept: %v", err)
	}
}
