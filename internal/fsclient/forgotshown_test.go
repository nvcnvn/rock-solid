package fsclient

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A lock carries another node's write past a successor whose predecessor owed nothing, but had shown the
// kernel an mtime 1 ns past the stored one: another node's commit was fetched while its own fsync was in
// flight. A process reads the counter under the lock and lets go, the daemon restarts, and the other node,
// its clock behind, raises the counter: its commit stores the mtime the kernel holds.
func TestALockCarriesAWriteAfterASuccessorForgotTheMtimeShownPastACommit(t *testing.T) {
	for _, c := range []struct {
		name    string
		restart bool
	}{{"same daemon", false}, {"successor", true}} {
		t.Run(c.name, func(t *testing.T) {
			h, k, w, r := markedFile(t, 2)
			ino := h.m.handles[r.Fh()].ino
			h.now += 5e9
			r.Read(0, 2*sim.PageSize)
			h.kernel(k, -1)
			w.Write(sim.PageSize, words(7, sim.PageSize, 64))
			h.kernel(k, -1)
			s := inFlight(h, func() { w.Fsync(); h.kernel(k, -1) })
			copy(h.data[ino], words(3, 0, 8))
			a := h.attr(ino)
			a.Mtime++
			h.setAttr(ino, a)
			r.Read(0, 8)
			h.kernel(k, -1)
			h.answerTxn(s)
			h.serve()
			h.deliver(k)
			if w.Busy() {
				t.Fatal("the fsync did not return")
			}

			r.Lock(true)
			h.kernel(k, -1)
			r.Read(0, 8)
			h.kernel(k, -1)
			if want := words(3, 0, 8); !bytes.Equal(r.Data, want) {
				t.Fatalf("read %x under the first lock, want %x", r.Data, want)
			}
			r.Lock(false)
			h.kernel(k, -1)
			if c.restart {
				h.successor(h.m.Handles(nil), h.m.Locks(nil))
			}
			counterElsewhere(h, ino)
			wantCounter(t, h, k, r)
		})
	}
}

// Another node writes a file and sets its mtime back, while the daemon is down or once its successor runs. The kernel
// holds that very mtime over its page of before the write, so the successor shows another one, though it cannot know
// of the write.
func TestALockCarriesAWriteWhoseMtimeWasSetBackBesideARestart(t *testing.T) {
	for _, down := range []bool{true, false} {
		h, k, _, r := markedFile(t, 1)
		ino := h.m.handles[r.Fh()].ino
		r.Read(0, 8)
		h.kernel(k, -1)
		hs, ls := h.m.Handles(nil), h.m.Locks(nil)
		if !down {
			h.successor(hs, ls)
		}
		was := h.attr(ino)
		counterElsewhere(h, ino)
		a := h.attr(ino)
		a.Mtime, a.SetBacks = was.Mtime, a.SetBacks+1
		h.setAttr(ino, a)
		if down {
			h.successor(hs, ls)
		}
		wantCounter(t, h, k, r)
	}
}

// A successor does not take the first mtime it reads for one its kernel was shown: a getxattr's answer shows none.
// The predecessor showed one past the stored one, which was set far back while it was down. The successor
// reads that for a getxattr, and the other node then sets the time forward again and writes, its clock behind:
// its commit stores the very mtime the kernel holds over its old page.
func TestALockCarriesAWriteAfterASuccessorReadAnMtimeItsKernelNeverSaw(t *testing.T) {
	h, k, w, r := markedFile(t, 2)
	ino := h.m.handles[r.Fh()].ino
	was := h.attr(ino)
	was.Mtime += 1e12
	h.setAttr(ino, was)
	for range 2 {
		w.Write(sim.PageSize, words(7, sim.PageSize, 64))
		h.kernel(k, -1)
		r.Read(0, 2*sim.PageSize)
		h.kernel(k, -1)
	}
	w.Write(sim.PageSize, words(7, sim.PageSize, 64))
	h.kernel(k, -1)
	r.Read(0, 8)
	h.kernel(k, -1)
	held := h.m.node(ino).mtime
	if held <= was.Mtime {
		t.Fatalf("the predecessor showed mtime %d, not past the stored %d", held, was.Mtime)
	}
	hs, ls := h.m.Handles(nil), h.m.Locks(nil)
	set := func(mtime int64) {
		a := h.attr(ino)
		a.Mtime, a.SetBacks = mtime, a.SetBacks+1
		h.setAttr(ino, a)
	}
	set(1e9)
	h.successor(hs, ls)
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpGetxattr, NodeID: ino, Name: []byte("user.x"), Size: 64}), ENODATA)
	set(held - 1)
	counterElsewhere(h, ino)
	wantCounter(t, h, k, r)
}

// A restart costs an open file its cached pages once: the first read that asks for the attributes drops them,
// and those after it find the mtime where it was. With no restart none does.
func TestARestartDropsAnOpenFilesPagesOnce(t *testing.T) {
	h, k, _ := pagedFile(t, 4)
	r := k.Process(1)
	r.Open("f", 2)
	h.kernel(k, -1)
	round := func() int {
		h.kreads = 0
		r.Lock(true)
		h.kernel(k, -1)
		for pg := range int64(4) {
			r.Read(pg*sim.PageSize, 8)
			h.kernel(k, -1)
		}
		r.Lock(false)
		h.kernel(k, -1)
		return h.kreads
	}
	all := round()
	for restarts, want := range []int{0, all, all} {
		if restarts > 0 {
			h.successor(h.m.Handles(nil), h.m.Locks(nil))
		}
		for i := range 4 {
			if got := round(); got != want {
				t.Errorf("round %d after %d restarts: %d READs, want %d", i, restarts, got, want)
			}
			want = 0
		}
	}
}
