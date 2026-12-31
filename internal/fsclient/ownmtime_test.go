package fsclient

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/sim"
)

// writtenAndSynced has w write page 1 and sync it, after r read page 0, and returns the file.
func writtenAndSynced(t *testing.T, plant func(p *plants)) (h *mount, k *sim.Mount, w, r *sim.Process, ino uint64) {
	h, k, w, r = markedFile(t, 2)
	if plant != nil {
		plant(&h.m.plant)
		h.m.plant.lockKeepsPages = true // It would hide the plant from a read under the lock.
	}
	ino = h.m.handles[r.Fh()].ino
	h.now += 5e9
	r.Read(0, sim.PageSize)
	h.kernel(k, -1)
	w.Write(sim.PageSize, words(7, sim.PageSize, sim.PageSize))
	h.kernel(k, -1)
	w.Fsync()
	h.kernel(k, -1)
	return h, k, w, r, ino
}

// The node's own commits leave its kernel's pages in place while it writes the file: each page dropped is one a READ can
// bring back old beside a write() that filled it and has yet to send its WRITE (issue #664).
func TestANodesOwnCommitsKeepItsKernelsPages(t *testing.T) {
	h, k, w, r, ino := writtenAndSynced(t, nil)
	h.kreads = 0
	for i := range uint64(3) {
		r.Read(0, 2*sim.PageSize) // Page 1 is the one w's write filled.
		h.kernel(k, -1)
		if want := h.data[ino][:2*sim.PageSize]; !bytes.Equal(r.Data, want) {
			t.Fatalf("round %d: the read does not return what the file holds", i)
		}
		w.Write(sim.PageSize, words(20+i, sim.PageSize, sim.PageSize))
		h.kernel(k, -1)
		w.Fsync()
		h.kernel(k, -1)
	}
	if h.kreads != 0 {
		t.Errorf("the kernel read %d pages again", h.kreads)
	}

	held := k.Mtime(ino)
	r.Stat()
	h.kernel(k, -1)
	if at := h.attr(ino).Mtime; k.Mtime(ino) != at || at == held {
		t.Errorf("a stat brought the mtime %d, not the stored %d; reads had left %d", k.Mtime(ino), at, held)
	}
}

// A page kept wrongly, here as the commit's comparison is planted away, is dropped within a second though the node goes on
// writing and committing.
func TestAPageKeptWronglyIsDroppedWithinASecond(t *testing.T) {
	h, k, w, r, _ := ownCommitOver(t, func(p *plants) { p.ownUnchecked = true })
	old := bytes.Clone(r.Data)
	for i := range uint64(11) {
		h.now += 1e8
		h.ctx.Now += keepsFor / 10
		w.Write(sim.PageSize, words(30+i, sim.PageSize, 64))
		h.kernel(k, -1)
		w.Fsync()
		h.kernel(k, -1)
		r.Read(0, 8)
		h.kernel(k, -1)
	}
	if want := words(8, 0, 8); bytes.Equal(old, want) || !bytes.Equal(r.Data, want) {
		t.Errorf("the read returned %x at first and %x after a second, not another page and then %x", old, r.Data, want)
	}
}

// ownCommitOver has the node's commit land on one another node made since the node last read the attributes, and r then
// read the bytes the other wrote under the lock.
func ownCommitOver(t *testing.T, plant func(p *plants)) (h *mount, k *sim.Mount, w, r *sim.Process, ino uint64) {
	h, k, w, r, ino = writtenAndSynced(t, plant)
	w.Write(sim.PageSize, words(9, sim.PageSize, 64))
	h.kernel(k, -1)
	s := inFlight(h, func() { w.Fsync(); h.kernel(k, -1) })
	counterElsewhere(h, ino)
	h.answerTxn(s)
	h.serve()
	h.deliver(k)
	h.kernel(k, -1)
	if w.Busy() {
		t.Fatal("the fsync did not return")
	}
	r.Lock(true)
	h.kernel(k, -1)
	r.Read(0, 8)
	h.kernel(k, -1)
	return h, k, w, r, ino
}

func ownCommitOverAnothers(t *testing.T, plant func(p *plants)) []byte {
	_, _, _, r, _ := ownCommitOver(t, plant)
	return r.Data
}

func TestANodesCommitOverAnothersShowsItsKernelTheOthersWrite(t *testing.T) {
	if got, want := ownCommitOverAnothers(t, nil), words(8, 0, 8); !bytes.Equal(got, want) {
		t.Errorf("the read under the lock returned %x, not %x, which the other node committed", got, want)
	}
}

// Planted ownUnchecked, the commit's answer hides the other node's.
func TestAnUncheckedOwnCommitHidesAnothersWrite(t *testing.T) {
	if got := ownCommitOverAnothers(t, func(p *plants) { p.ownUnchecked = true }); bytes.Equal(got, words(8, 0, 8)) {
		t.Error("the planted bug went unseen")
	}
}

// truncateHidesAnswer returns what a read under the lock gives of another node's write, after a truncate: a read beside that is answered with another node's commit, which the kernel discards, as it takes no attributes
// while it changes the size, and it takes those of the truncate without dropping a page.
func truncateHidesAnswer(t *testing.T, plant func(p *plants)) []byte {
	h, k, w, r, ino := writtenAndSynced(t, plant)
	r.Read(0, 8)
	h.kernel(k, -1)
	w.Write(sim.PageSize, words(9, sim.PageSize, 64))
	h.kernel(k, -1)
	s := inFlight(h, func() {
		w.Truncate(2 * sim.PageSize)
		h.kernel(k, -1)
		h.settleToTxn()
		h.m.OpenerDone(&h.ctx, h.openers[0].Token, &Creds{Call: CallTruncate}, &h.out)
		h.openers = nil
		h.serve()
	})
	landed := h.apply(s.Txn)
	counterElsewhere(h, ino)
	r.Read(0, 8)
	h.kernel(k, -1)
	h.m.TxnDone(&h.ctx, s.Token, &landed, nil, &h.out)
	h.serve()
	h.deliver(k)
	h.kernel(k, -1)
	if w.Busy() || r.Busy() {
		t.Fatal("the truncate or the read beside it did not return")
	}
	r.Lock(true)
	h.kernel(k, -1)
	r.Read(0, 8)
	h.kernel(k, -1)
	return r.Data
}

func TestALockCarriesAWriteWhoseMtimeATruncateHadTheKernelDiscard(t *testing.T) {
	if got, want := truncateHidesAnswer(t, nil), words(8, 0, 8); !bytes.Equal(got, want) {
		t.Errorf("the read under the lock returned %x, not %x, which the other node committed", got, want)
	}
}

// Planted setattrKeepsSeen, the read keeps the page from before that write.
func TestATruncateThatKeepsTheClaimHidesAnothersWrite(t *testing.T) {
	if got := truncateHidesAnswer(t, func(p *plants) { p.setattrKeepsSeen = true }); bytes.Equal(got, words(8, 0, 8)) {
		t.Error("the planted bug went unseen")
	}
}

// ownCommitWhileOwed has another node write the file and set its mtime back, a stat give the kernel that same mtime, and the
// node commit a write of its own, and returns what a read under the lock then gives of the bytes the other wrote.
func ownCommitWhileOwed(t *testing.T, plant func(p *plants)) []byte {
	h, k, w, r, ino := writtenAndSynced(t, plant)
	r.Stat()
	h.kernel(k, -1)
	r.Read(0, 8)
	h.kernel(k, -1)
	copy(h.data[ino], words(8, 0, 8))
	a := h.attr(ino)
	a.Ctime, a.SetBacks = a.Ctime+2, a.SetBacks+1
	h.setAttr(ino, a)
	w.Write(sim.PageSize, words(9, sim.PageSize, 64)) // It has the stat ask the daemon.
	h.kernel(k, -1)
	w.Stat()
	h.kernel(k, -1)
	w.Fsync()
	h.kernel(k, -1)
	r.Lock(true)
	h.kernel(k, -1)
	r.Read(0, 8)
	h.kernel(k, -1)
	return r.Data
}

func TestANodesCommitKeepsNoPageFromBeforeAnMtimeSetBack(t *testing.T) {
	if got, want := ownCommitWhileOwed(t, nil), words(8, 0, 8); !bytes.Equal(got, want) {
		t.Errorf("the read under the lock returned %x, not %x, which the other node committed", got, want)
	}
}

// Planted owedIsSeen, the read keeps the page from before that write.
func TestAStatTakenForTheOwedMtimeHidesAnothersWrite(t *testing.T) {
	if got := ownCommitWhileOwed(t, func(p *plants) { p.owedIsSeen = true }); bytes.Equal(got, words(8, 0, 8)) {
		t.Error("the planted bug went unseen")
	}
}

// A punch by a node whose clock is behind the file's mtime sets no time back: its answer brings the kernel no attributes,
// and the node's next commit could store the mtime the kernel holds over a page from before another node's write.
func TestAPunchUnderAnMtimeAheadOfTheClockHidesNoOthersWrite(t *testing.T) {
	h, k, w, r, ino := writtenAndSynced(t, nil)
	w.Utimes(h.now + 5e9)
	h.kernel(k, -1)
	r.Read(0, 8)
	h.kernel(k, -1)
	h.now = k.Mtime(ino) // The clock of the punch reads what the kernel holds.
	counterElsewhere(h, ino)
	w.Punch(sim.PageSize, sim.PageSize)
	h.kernel(k, -1)
	r.Lock(true)
	h.kernel(k, -1)
	r.Read(0, 8)
	h.kernel(k, -1)
	if want := words(8, 0, 8); !bytes.Equal(r.Data, want) {
		t.Errorf("the read under the lock returned %x, not %x, which the other node committed", r.Data, want)
	}
}

// Whatever another node did to the file while a commit of this one was in flight, and whichever call commits, a read under
// the lock returns the other's write.
func TestALockCarriesAWriteBesideACommitInFlight(t *testing.T) {
	fsync, closes := (*sim.Process).Fsync, (*sim.Process).Close
	for _, c := range []struct {
		name   string
		commit func(w *sim.Process)
		did    func(h *mount, ino uint64)
	}{
		{"a write", fsync, counterElsewhere},
		{"a write under its old mtime", fsync, func(h *mount, ino uint64) {
			copy(h.data[ino], words(8, 0, 8))
			a := h.attr(ino)
			a.Ctime, a.SetBacks = max(a.Ctime, a.Mtime)+1, a.SetBacks+1
			h.setAttr(ino, a)
		}},
		{"a close's commit", closes, counterElsewhere},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, k, w, r, ino := writtenAndSynced(t, nil)
			r.Stat()
			h.kernel(k, -1)
			r.Read(0, 8)
			h.kernel(k, -1)
			w.Write(sim.PageSize, words(9, sim.PageSize, 64))
			h.kernel(k, -1)
			s := inFlight(h, func() { c.commit(w); h.kernel(k, -1) })
			c.did(h, ino)
			h.answerTxn(s)
			h.serve()
			h.deliver(k)
			h.kernel(k, -1)
			r.Lock(true)
			h.kernel(k, -1)
			r.Read(0, 8)
			h.kernel(k, -1)
			if want := words(8, 0, 8); !bytes.Equal(r.Data, want) {
				t.Errorf("the read under the lock returned %x, not %x, which the other node committed", r.Data, want)
			}
		})
	}
}

// A write over bytes read back from the daemon has the kernel drop the pages, though a commit of the node's own was in
// flight at the write and stores a later mtime than the write's, as the wall clock was set back meanwhile.
func TestAWriteOverReadBackBytesDropsThePagesWhateverCommitLandsAfter(t *testing.T) {
	h, k, w, r, ino := writtenAndSynced(t, nil)
	w2 := k.Process(4)
	w2.Open("f", 2)
	h.kernel(k, -1)
	r.Read(0, 8)
	h.kernel(k, -1)
	h.now += 1e9
	w.Write(sim.PageSize, words(9, sim.PageSize, 64))
	h.kernel(k, -1)
	s := inFlight(h, func() { w.Fsync(); h.kernel(k, -1) })
	k.DropCache(ino)
	r.Read(sim.PageSize, 8)
	h.kernel(k, -1)
	h.now -= 5e8
	w2.Write(sim.PageSize, words(6, sim.PageSize, 64))
	h.kernel(k, -1)
	h.answerTxn(s)
	h.serve()
	h.deliver(k)
	h.kernel(k, -1)
	h.kreads = 0
	r.Read(sim.PageSize, 8)
	h.kernel(k, -1)
	if h.kreads == 0 {
		t.Error("the kernel was left the page")
	}
}

// The commit an unlock makes keeps the pages as an fsync's does, and an fstat after a read that kept them still shows the
// time the commit stored.
func TestAnUnlocksCommitKeepsThePagesAndAStatShowsItsTime(t *testing.T) {
	h, k, w, r, ino := writtenAndSynced(t, nil)
	w.Lock(true)
	h.kernel(k, -1)
	r.Read(0, sim.PageSize)
	h.kernel(k, -1)
	w.Write(sim.PageSize, words(9, sim.PageSize, sim.PageSize))
	h.kernel(k, -1)
	w.Lock(false)
	h.kernel(k, -1)
	h.kreads = 0
	r.Read(0, 2*sim.PageSize)
	h.kernel(k, -1)
	if h.kreads != 0 {
		t.Errorf("the kernel read %d pages again", h.kreads)
	}
	r.Stat()
	h.kernel(k, -1)
	if at := h.attr(ino).Mtime; k.Mtime(ino) != at {
		t.Errorf("the fstat shows the mtime %d, not the stored %d", k.Mtime(ino), at)
	}
}
