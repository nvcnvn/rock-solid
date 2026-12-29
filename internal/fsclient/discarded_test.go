package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/meta"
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

// A lock carries another node's write whose mtime was set back to the one the kernel holds, made between this
// node's commit and its answer. The kernel discarded the answer that showed a read a new mtime for it, so the
// commit's leaves the next read one to be shown still.
func TestALockCarriesAWriteSetBackBetweenACommitAndItsAnswer(t *testing.T) {
	h, k, ino := pagedFile(t, 2)
	r, w, s, x := k.Process(1), k.Process(2), k.Process(3), k.Process(4)
	for _, p := range []*sim.Process{r, w, s, x} {
		p.Open("f", 2)
	}
	h.kernel(k, -1)
	r.Read(0, 8)
	h.kernel(k, -1)
	held := h.attr(ino)

	h.now += 5e9
	w.Write(sim.PageSize, words(7, sim.PageSize, 8))
	h.kernel(k, -1)
	commit := inFlight(h, func() { w.Fsync(); h.kernel(k, -1) })
	var res meta.Result
	if err := h.s.Apply(commit.Txn, &res); err != nil {
		t.Fatal(err)
	}
	a := h.attr(ino)
	a.Mtime, a.SetBacks, a.Ctime = held.Mtime-1, a.SetBacks+1, a.Ctime+1
	h.setAttr(ino, a)
	counterElsewhere(h, ino)

	x.Write(2*sim.PageSize, words(9, 2*sim.PageSize, 8))
	write, ok := k.Read()
	if !ok {
		t.Fatal("no WRITE sent")
	}
	s.Read(0, 8)
	h.kernel(k, -1)
	if n := h.m.node(ino); !n.owed || k.Mtime(ino) != held.Mtime {
		t.Fatalf("a new mtime owed to reads: %v; the kernel holds %d, not %d", n.owed, k.Mtime(ino), held.Mtime)
	}
	h.m.TxnDone(&h.ctx, commit.Token, &res, nil, &h.out)
	h.serve()
	h.deliver(k)
	h.frame(k, write)
	h.kernel(k, -1)
	wantCounter(t, h, k, r)
}

// A lock carries another node's write whose mtime was set back, read through a handle whose open dropped the
// pages at an earlier such write. The new mtime reads were owed then is the one they are owed now, as a utimes
// of the node's own between the two took it back.
func TestALockCarriesAWriteSetBackAfterAnOpenAtAnEarlierOne(t *testing.T) {
	h, k, ino := pagedFile(t, 1)
	first, r := k.Process(1), k.Process(2)
	first.Open("f", 2)
	h.kernel(k, -1)
	first.Read(0, 8)
	h.kernel(k, -1)
	held := h.attr(ino).Mtime
	setBack := func() {
		a := h.attr(ino)
		a.Mtime, a.SetBacks = held, a.SetBacks+1
		h.setAttr(ino, a)
	}

	setBack()
	r.Open("f", 2)
	h.kernel(k, -1)
	drops := h.m.handles[r.Fh()].drops
	r.Read(0, 8)
	h.kernel(k, -1)
	r.Utimes(held)
	h.kernel(k, -1)
	r.Read(0, 8)
	h.kernel(k, -1)
	if drops == 0 || k.Mtime(ino) != held {
		t.Fatalf("the open dropped pages at change %d, and the kernel holds mtime %d, not %d", drops, k.Mtime(ino), held)
	}

	counterElsewhere(h, ino)
	setBack()
	wantCounter(t, h, k, r)
}
