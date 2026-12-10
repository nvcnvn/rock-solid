package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A store's throughput is the bytes its reads and writes asked for over the last minute, a second's
// share each, and nothing once a minute has passed without either.
func TestThroughputIsTheLastMinutesReadsAndWrites(t *testing.T) {
	t.Parallel()
	h := newHarness(t, testConfig())
	h.sync(h.write(chunkC, 0, fill(2*core.BlockSize, 0x11), 0))
	h.sync(h.write(chunkC, 2*core.BlockSize, fill(core.BlockSize, 0x22), 0))
	h.sync(h.read(chunkC, 0, 3*core.BlockSize))
	if r, w := h.s.Throughput(h.ctx.Now); r != 3*core.BlockSize/60 || w != 3*core.BlockSize/60 {
		t.Fatalf("throughput reads %d and writes %d bytes a second, want %d each", r, w, 3*core.BlockSize/60)
	}
	if r, w := h.s.Throughput(h.ctx.Now + 70_000_000); r != 0 || w != 0 {
		t.Fatalf("a minute later throughput reads %d and writes %d bytes a second", r, w)
	}
}
