package fsclient

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// lockedReaders has two processes of a node read a page the kernel held since before another node's
// commit, at once and with the file's lock taken after that commit, and returns what each read.
func lockedReaders(t *testing.T, p plants) (a, b []byte) {
	h, k, ino := pagedFile(t, 1)
	h.m.plant = p
	r, r2 := k.Process(1), k.Process(2)
	r.Open("f", 2)
	r2.Open("f", 2)
	h.kernel(k, -1)
	r.Read(0, 8)
	h.kernel(k, -1)
	copy(h.data[ino], words(8, 0, 8))
	at := h.attr(ino)
	at.Mtime++
	h.setAttr(ino, at)
	r.Lock(true)
	h.kernel(k, -1)
	r2.Read(0, 8)
	r.Read(0, 8)
	var asked [][]byte
	for fr, ok := k.Read(); ok; fr, ok = k.Read() {
		asked = append(asked, fr)
	}
	for _, fr := range asked {
		h.frame(k, fr)
	}
	h.kernel(k, -1)
	return r.Data, r2.Data
}

// The kernel stores an answer's new mtime before it drops the pages, and a second process that reads in
// between has the old page: under the lock both read the last holder's writes all the same (issue #676).
func TestTwoReadersUnderALockReadTheLastHoldersWrites(t *testing.T) {
	want := words(8, 0, 8)
	if a, b := lockedReaders(t, plants{}); !bytes.Equal(a, want) || !bytes.Equal(b, want) {
		t.Errorf("the reads returned %x and %x, not %x", a, b, want)
	}
	if a, b := lockedReaders(t, plants{lockKeepsPages: true}); bytes.Equal(a, want) && bytes.Equal(b, want) {
		t.Error("a grant that leaves the pages went unseen")
	}
}

// A lock that takes the session's key is answered once the kernel dropped the file's pages, and no
// sooner: READs are served meanwhile, a second lock of the file waits for the same drop, an interrupt
// fails neither, and a lock under the key held asks for no other drop.
func TestALockWaitsForTheKernelsPagesToBeDropped(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "db")
	h.ok(h.write(ino, fh, 0, words(1, 0, 8)))
	h.keepDrops = true
	first := h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, 0, fuseproto.LockRead, false))
	second := h.send(lk(fuseproto.OpSetlkw, ino, fh, 2, 0, 0, fuseproto.LockRead, false))
	h.send(fuseproto.Request{Opcode: fuseproto.OpInterrupt, Interrupted: first})
	if len(h.drops) != 1 || h.drops[0].Ino != ino || h.replied(first) || h.replied(second) {
		t.Fatalf("drops %+v asked, the locks answered %v and %v", h.drops, h.replied(first), h.replied(second))
	}
	if got := h.read(ino, fh, 0, 8); !bytes.Equal(got, words(1, 0, 8)) {
		t.Fatalf("a READ during the drop returned %x", got)
	}
	h.m.DropDone(&h.ctx, h.drops[0].Token, DropSized, &h.out)
	h.serve()
	h.ok(first)
	h.ok(second)
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 1, 1, fuseproto.LockWrite, false)))
	if len(h.drops) != 1 {
		t.Fatalf("%d drops for one taking of the key", len(h.drops))
	}
}

// A lock whose session ends while the kernel drops the pages fails: the key went with the session.
func TestALockWhoseSessionEndsDuringTheDropFails(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "db")
	h.keepDrops = true
	u := h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, 0, fuseproto.LockWrite, false))
	h.m.SetSession(9, &h.out)
	h.serve()
	h.m.DropDone(&h.ctx, h.drops[0].Token, DropSized, &h.out)
	h.serve()
	h.errno(u, EIO)
}

// Every request that may hold a page of the file locked in the kernel is answered while a grant waits for
// the drop, which would never end otherwise.
func TestWritesAreAnsweredWhileALockWaitsForTheDrop(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "db")
	h.ok(h.write(ino, fh, 0, words(1, 0, 8)))
	h.keepDrops = true
	u := h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, 0, fuseproto.LockWrite, false))
	h.ok(h.write(ino, fh, 8, words(2, 0, 8)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Offset: 16, Size: 8, Data: words(3, 0, 8), Flags: 0o2000 | 1}))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: fh}))
	flock := h.send(lk(fuseproto.OpSetlkw, ino, fh, 2, 0, 0, fuseproto.LockWrite, true))
	if len(h.drops) != 2 || h.replied(u) || h.replied(flock) {
		t.Fatalf("drops %+v asked, the fcntl lock and the flock answered %v and %v", h.drops, h.replied(u), h.replied(flock))
	}
	for _, d := range h.drops {
		h.m.DropDone(&h.ctx, d.Token, DropSized, &h.out)
		h.serve()
	}
	h.ok(u)
	h.ok(flock)
}

// The kernel may have dropped a page a write() had filled and not sent yet, and a READ put the old bytes back:
// a WRITE over a READ after a lock's drop shows a new mtime.
func TestAWriteOverAReadAfterALocksDropMovesItsMtime(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
	h.mtime(ino)
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, 0, fuseproto.LockWrite, false)))
	h.rw(ino, fh, 0, 64)
	if !h.reported(ino) {
		t.Fatal("a write over a read after a lock's drop left the mtime")
	}
}

// Another node wrote a file under its lock, and then a process's own request for the lock took the key with
// its answer lost. The lock is granted under the key the session then finds only once the kernel dropped the
// file's pages, also beside a listed owner whose unlock had landed before the other node's lock, its answer
// lost too.
func TestALockUnderAFoundKeyWaitsForTheDrop(t *testing.T) {
	for _, listed := range []bool{false, true} {
		a := newMount(t, Config{})
		b := otherNode(a)
		ino, fh := a.create(meta.RootInode, "db")
		fh2, bh := a.open(ino).Fh, b.open(ino).Fh
		if listed {
			a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, 0, fuseproto.LockWrite, false)))
			landedUnanswered(t, a, lk(fuseproto.OpSetlk, ino, fh, 1, 0, 0, fuseproto.LockUnlock, false), meta.ErrHalted, func() {})
		}
		b.ok(b.send(lk(fuseproto.OpSetlk, ino, bh, 3, 0, wholeFile, fuseproto.LockWrite, false)))
		b.ok(b.write(ino, bh, 0, words(2, 0, 8)))
		b.ok(b.send(lk(fuseproto.OpSetlk, ino, bh, 3, 0, wholeFile, fuseproto.LockUnlock, false)))
		b.settle()
		a.keepDrops = true
		lock := lk(fuseproto.OpSetlk, ino, fh2, 2, 1, 1, fuseproto.LockWrite, false)
		landedUnanswered(t, a, lock, meta.ErrHalted, func() {})
		a.settle()
		u := a.send(lock)
		for i := 0; i < 20 && !answered(a, u) && len(a.drops) == 0; i++ {
			a.settle()
			a.pollOnce()
		}
		if answered(a, u) || len(a.drops) != 1 {
			t.Fatalf("listed owner %v: the lock answered %v with the drops %+v asked", listed, answered(a, u), a.drops)
		}
		a.m.DropDone(&a.ctx, a.drops[0].Token, DropSized, &a.out)
		a.serve()
		a.ok(u)
	}
}

// A successor's first grant under the key its predecessor's owner holds waits for the drop, as the state does
// not tell whether that owner's unlock landed, and the trace names it as one that left the key as it was.
func TestALockUnderAPredecessorsKeyWaitsForTheDrop(t *testing.T) {
	f := &fileTrace{}
	h := newMount(t, Config{Trace: f.on(1)})
	ino, fh := h.create(meta.RootInode, "db")
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, 0, fuseproto.LockRead, false)))
	h.successor(h.m.Handles(nil), h.m.Locks(nil))
	h.settle()
	h.keepDrops, f.recs = true, nil
	u := h.send(lk(fuseproto.OpSetlk, ino, fh, 2, 0, 0, fuseproto.LockRead, false))
	h.settle()
	if h.replied(u) || len(h.drops) != 1 {
		t.Fatalf("the lock answered %v with the drops %+v asked", h.replied(u), h.drops)
	}
	h.m.DropDone(&h.ctx, h.drops[0].Token, DropSized, &h.out)
	h.serve()
	h.ok(u)
	if n := len(f.recs); n != 1 || trace.FileStep(f.recs[0].Fields[2]) != trace.FileLockShared {
		t.Errorf("the grant left the trace %+v", f.recs)
	}
}
