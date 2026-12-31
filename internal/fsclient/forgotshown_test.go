package fsclient

import (
	"bytes"
	"fmt"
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

// A restart costs an open file, its lock held all along, its cached pages once: the first read that asks for the attributes drops them,
// and those after it find the mtime where it was. With no restart none does.
func TestARestartDropsAnOpenFilesPagesOnce(t *testing.T) {
	h, k, _ := pagedFile(t, 4)
	r := k.Process(1)
	r.Open("f", 2)
	h.kernel(k, -1)
	r.Lock(true)
	h.kernel(k, -1)
	round := func() int {
		h.kreads = 0
		for pg := range int64(4) {
			r.Read(pg*sim.PageSize, 8)
			h.kernel(k, -1)
		}
		return h.kreads
	}
	all := round()
	for restarts, want := range []int{0, all, all} {
		if restarts > 0 {
			h.successor(h.m.Handles(nil), h.m.Locks(nil))
			h.deliver(k)
		}
		for i := range 4 {
			if got := round(); got != want {
				t.Errorf("round %d after %d restarts: %d READs, want %d", i, restarts, got, want)
			}
			want = 0
		}
	}
}

// The mtime a node stores after a restart is the clock's, though one the kernel is still to be shown is past it: writes
// synced faster than that one's shift, with no stat between, do not carry the file's mtime away from the clock.
func TestSyncsAfterARestartKeepTheMtimeWithTheClock(t *testing.T) {
	for _, c := range []struct {
		name  string
		n     int
		write func(w *sim.Process, i int)
	}{
		{"writes inside the size", 2000, func(w *sim.Process, i int) { w.Write(0, words(uint64(i+10), 0, 8)) }},
		{"writes at the end", 200, func(w *sim.Process, i int) { w.Write(int64(sim.PageSize+8*i), words(9, 0, 8)) }},
		{"a truncate after a write", 2, func(w *sim.Process, i int) {
			if i == 0 {
				w.Write(0, words(9, 0, 8))
			} else {
				w.Truncate(100)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, k, w, _ := markedFile(t, 1)
			ino := h.m.handles[w.Fh()].ino
			h.successor(h.m.Handles(nil), h.m.Locks(nil))
			h.now = h.attr(ino).Mtime + 1e9
			for i := range c.n {
				h.now += 300_000
				c.write(w, i)
				h.kernel(k, -1)
				w.Fsync()
				h.kernel(k, -1)
			}
			if got := h.attr(ino).Mtime; got != h.now {
				t.Errorf("the stored mtime is %d ns past the clock", got-h.now)
			}
		})
	}
}

// The kernel holds a file no process has open as the daemon restarts, with the mtime the stopped one gave it. A process
// opens it by that inode and reads it, and another node writes under the lock, its commit storing the mtime the kernel holds.
func TestALockCarriesAWriteToAFileOpenedOnlyAfterTheRestart(t *testing.T) {
	for i := range 4 {
		restart, back := i&1 != 0, i&2 != 0
		t.Run(fmt.Sprintf("restart %t, set back %t", restart, back), func(t *testing.T) {
			h, k, ino := pagedFile(t, 1)
			first, r := k.Process(1), k.Process(2)
			first.Open("f", 2)
			h.kernel(k, -1)
			first.Read(0, 8)
			h.kernel(k, -1)
			first.Close()
			h.kernel(k, -1)
			for _, a := range h.m.Handles(nil) { // The one pagedFile's create left.
				h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: a.Ino, Fh: a.Fh}))
			}
			if !back { // The kernel holds the mtime the other node's next commit stores.
				a := h.attr(ino)
				a.Mtime--
				h.setAttr(ino, a)
			}
			if restart {
				h.successor(h.m.Handles(nil), h.m.Locks(nil))
			}
			r.OpenInode(ino, 2)
			h.kernel(k, -1)
			r.Read(0, 8)
			h.kernel(k, -1)
			counterElsewhere(h, ino)
			if a := h.attr(ino); back {
				a.Mtime, a.SetBacks = a.Mtime-1, a.SetBacks+1
				h.setAttr(ino, a)
			}
			wantCounter(t, h, k, r)
		})
	}
}
