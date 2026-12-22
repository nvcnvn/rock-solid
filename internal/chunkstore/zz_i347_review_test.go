package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A held gated write is still logged again on a disk filled past its write_limit. The store looks for
// one to log again each quarter window of written bytes, and refused writes add none, so a disk that
// fills just before a look never looks again: every later write fails while the PG is undecided.
func TestZZIssue347(t *testing.T) {
	t.Parallel()
	x := newHeldRun(t)
	for c := uint32(100); x.h.s.Log().FreeOutsideReserve() > 10; c++ {
		for off := uint32(0); off < 64*core.BlockSize; off += 16 * core.BlockSize {
			x.h.sync(x.h.write(chunk(c), off, fill(16*core.BlockSize, byte(c)), 0))
		}
	}
	window := int(x.cfg.Log.MaxReplayBytes / core.BlockSize)
	failed := 0
	for i := range window {
		data := make([]byte, 4*core.BlockSize)
		x.r.Fill(data)
		c, off := 1+uint32(x.r.Below(2)), uint32(x.r.Below(16))*4*core.BlockSize
		id := x.h.write(chunk(c), off, data, 0)
		x.h.settle()
		if err := x.h.reply(id).Err; err != nil && i >= window-100 {
			failed++
		}
	}
	if failed > 0 {
		t.Fatalf("%d of the last 100 overwrites failed with the gated write undecided (floor %+v, free outside the reserve %d)", failed, x.h.s.ReplayFloor(), x.h.s.Log().FreeOutsideReserve())
	}
}
