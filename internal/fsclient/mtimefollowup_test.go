package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/sim"
)

// The same across a restart: the successor does not know the mtime its predecessor showed.
func TestALockCarriesAWriteAfterASuccessorForgotTheShownMtime(t *testing.T) {
	h, k, w, r := markedFile(t, 2)
	ino := h.m.handles[r.Fh()].ino
	r.Read(0, 2*sim.PageSize)
	h.kernel(k, -1)
	w.Write(sim.PageSize, words(7, sim.PageSize, 64))
	h.kernel(k, -1)
	r.Read(0, 8)
	h.kernel(k, -1)
	h.successor(h.m.Handles(nil), h.m.Locks(nil))
	counterElsewhere(h, ino)
	wantCounter(t, h, k, r)
}

// Another node writes the counter and sets the mtime back, as rsync -t --inplace or touch -r does.
func TestALockCarriesAWriteWhoseMtimeWasSetBack(t *testing.T) {
	h, k, _, r := markedFile(t, 2)
	ino := h.m.handles[r.Fh()].ino
	r.Read(0, 8)
	h.kernel(k, -1)
	copy(h.data[ino], words(8, 0, 8))
	a := h.attr(ino)
	a.Ctime = max(a.Ctime, a.Mtime) + 2
	h.setAttr(ino, a)
	wantCounter(t, h, k, r)
}
