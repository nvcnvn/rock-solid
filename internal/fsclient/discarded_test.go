package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A lock carries another node's write whose mtime was set back to just before the one the kernel holds. The daemon
// showed a later one since, in an answer the kernel discarded as a write past the file's size was under way.
func TestALockCarriesAWriteSetBackToBeforeAnMtimeTheKernelKeptOverALaterAnswer(t *testing.T) {
	h, k, ino := pagedFile(t, 2)
	r, w, s := k.Process(1), k.Process(2), k.Process(3)
	for _, p := range []*sim.Process{r, w, s} {
		p.Open("f", 2)
	}
	h.kernel(k, -1)
	r.Read(0, 8)
	h.kernel(k, -1)
	held := h.attr(ino)
	a := held
	a.Mtime += 5
	h.setAttr(ino, a)

	w.Write(sim.PageSize, words(7, sim.PageSize, 8))
	h.kernel(k, -1)
	w.Write(2*sim.PageSize, words(9, 2*sim.PageSize, 8))
	write, ok := k.Read()
	if !ok {
		t.Fatal("no WRITE sent")
	}
	s.Stat()
	h.kernel(k, -1)
	if got := h.m.node(ino).top; got != a.Mtime {
		t.Fatalf("the stat's answer showed mtime %d, not %d", got, a.Mtime)
	}
	h.frame(k, write)
	h.kernel(k, -1)
	w.Fsync()
	h.kernel(k, -1)

	a = h.attr(ino)
	a.Mtime, a.SetBacks = held.Mtime-2, a.SetBacks+1
	h.setAttr(ino, a)
	counterElsewhere(h, ino)
	wantCounter(t, h, k, r)
}
