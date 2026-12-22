package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A lock carries another node's write past this node's commit of a size its own write extended,
// which the kernel holds already: only the mtime tells it of the other's write.
func TestALockCarriesAWriteAnExtendingCommitLandedOn(t *testing.T) {
	h, k, w, r := markedFile(t, 2)
	ino := h.m.handles[r.Fh()].ino
	r.Read(0, 2*sim.PageSize)
	h.kernel(k, -1)
	h.now += 5e9
	w.Write(sim.PageSize, words(7, sim.PageSize, 64))
	h.kernel(k, -1)
	w.Write(2*sim.PageSize, words(7, 2*sim.PageSize, 64))
	h.kernel(k, -1)
	r.Read(0, 8)
	h.kernel(k, -1)
	counterElsewhere(h, ino)
	w.Fsync()
	h.kernel(k, -1)
	if got := h.attr(ino).Size; got != 2*sim.PageSize+64 {
		t.Fatalf("the fsync committed size %d", got)
	}
	wantCounter(t, h, k, r)
}
