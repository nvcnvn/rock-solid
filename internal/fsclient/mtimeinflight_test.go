package fsclient

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/sim"
)

// counterElsewhere has another node, its clock behind, write the counter page under the lock and commit.
func counterElsewhere(h *mount, ino uint64) {
	copy(h.data[ino], words(8, 0, 8))
	a := h.attr(ino)
	a.Mtime++
	h.setAttr(ino, a)
}

func wantCounter(t *testing.T, h *mount, k *sim.Mount, r *sim.Process) {
	t.Helper()
	r.Lock(true)
	h.kernel(k, -1)
	r.Read(0, 8)
	h.kernel(k, -1)
	if want := words(8, 0, 8); !bytes.Equal(r.Data, want) {
		t.Fatalf("the read under the lock returned %x, not the counter %x the other node committed before the grant", r.Data, want)
	}
}

// A lock carries another node's write past this node's own commit that was in flight while the node
// showed its kernel a later mtime: the commit's stored mtime takes the other's place, and the node
// goes on showing the mtime its kernel holds.
func TestALockCarriesAWriteACommitInFlightLandedOn(t *testing.T) {
	h, k, w, r := markedFile(t, 2)
	ino := h.m.handles[r.Fh()].ino
	h.now += 5e9
	w2 := k.Process(4)
	w2.Open("f", 2)
	h.kernel(k, -1)
	r.Read(0, 2*sim.PageSize)
	h.kernel(k, -1)
	w.Write(sim.PageSize, words(7, sim.PageSize, 64))
	h.kernel(k, -1)

	h.held = true
	w.Close()
	h.kernel(k, -1)
	sent := h.sent
	h.sent, h.held = nil, false
	if len(sent) != 1 {
		t.Fatalf("the close sent %d Txns, not its commit", len(sent))
	}

	r.Read(sim.PageSize, 8)
	h.kernel(k, -1)
	h.now += 1e6
	w2.Write(sim.PageSize, words(6, sim.PageSize, 64))
	h.kernel(k, -1)
	r.Read(0, 8)
	h.kernel(k, -1)

	counterElsewhere(h, ino)
	h.answerTxn(sent[0])
	h.serve()
	h.deliver(k)
	if w.Busy() {
		t.Fatal("the close did not return")
	}
	wantCounter(t, h, k, r)
}

// A lock carries another node's write the same with no write of the node's in flight: it fetches one commit of the other's while its own is in
// flight, which moves the mtime it shows onto the one its commit stores, and the other commits again.
func TestALockCarriesAWriteAFetchMovedTheShownMtimeOnto(t *testing.T) {
	h, k, w, r := markedFile(t, 2)
	ino := h.m.handles[r.Fh()].ino
	h.now += 5e9
	r.Read(0, 2*sim.PageSize)
	h.kernel(k, -1)
	w.Write(sim.PageSize, words(7, sim.PageSize, 64))
	h.kernel(k, -1)

	h.held = true
	w.Fsync()
	h.kernel(k, -1)
	sent := h.sent
	h.sent, h.held = nil, false
	if len(sent) != 1 {
		t.Fatalf("the fsync sent %d Txns, not its commit", len(sent))
	}
	copy(h.data[ino], words(3, 0, 8))
	a := h.attr(ino)
	a.Mtime++
	h.setAttr(ino, a)
	r.Read(0, 8)
	h.kernel(k, -1)
	if want := words(3, 0, 8); !bytes.Equal(r.Data, want) {
		t.Fatalf("read %x, want %x", r.Data, want)
	}

	counterElsewhere(h, ino)
	h.answerTxn(sent[0])
	h.serve()
	h.deliver(k)
	if w.Busy() {
		t.Fatal("the fsync did not return")
	}
	wantCounter(t, h, k, r)
}
