package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

var (
	incUnlisted = chunkstore.SessionTable{Version: 1, Acked: 1, Next: 10, Live: []uint64{7, 8}, Incs: []uint64{1, 1}}
	incListed   = chunkstore.SessionTable{Version: 2, Acked: 2, Next: 10, Live: []uint64{7, 8}, Incs: []uint64{2, 1}}
)

// restartUnlisted restarts a's daemon: the successor adopts its handles and locks while its node's
// table does not list incarnation 2 yet, so a close's release of an adopted lock parks.
func restartUnlisted(a *mount) {
	hs, ls := a.m.Handles(nil), a.m.Locks(nil)
	a.reads, a.sent = nil, nil
	a.m = New(a.m.cfg)
	a.m.left = meta.SessionLease
	a.m.nextFh, a.m.lockVal, a.m.inc = 1<<40, []byte{2}, 2
	a.m.SetSessions(&incUnlisted)
	a.m.adopt(hs, &a.out)
	a.m.adoptLocks(ls, &a.out)
	a.serve()
}

// listInc gives a's node a table listing incarnation 2, which wakes the parked releases.
func listInc(a *mount) {
	a.m.SetSessions(&incListed)
	if a.m.incWait && a.m.incAt != 0 {
		a.m.incListed(&a.out)
	}
	a.serve()
}

func answered(a *mount, unique uint64) bool {
	for _, b := range a.replies {
		if le.Uint64(b[8:]) == unique {
			return true
		}
	}
	return false
}

// A process closes one of two open files of the file while its release parks, and locks again
// through the other: the lock keeps its key once the release lands.
func TestRelockThroughAnotherFdAfterACloseKeepsTheKey(t *testing.T) {
	a := newMount(t, Config{})
	ino, fh := a.create(meta.RootInode, "f")
	fh2 := a.open(ino).Fh
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockRead, false)))
	restartUnlisted(a)
	a.ok(a.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 1}))
	relock := a.send(lk(fuseproto.OpSetlkw, ino, fh2, 1, 0, wholeFile, fuseproto.LockRead, false))
	a.ok(a.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 3}))
	listInc(a)
	a.ok(relock)
	b := sessionNode(a, 8, incListed)
	if errno, _ := b.reply(b.send(lk(fuseproto.OpSetlk, ino, b.open(ino).Fh, 3, 0, wholeFile, fuseproto.LockWrite, false))); errno == 0 {
		t.Fatalf("two holders; keys %+v", lockKeys(a, ino))
	}
}

// An owner with locks on two files closes one: its lock on the other is not held behind the
// parked release, and both locks it then holds keep their keys.
func TestAnOwnersOtherFileIsNotHeldBehindItsParkedRelease(t *testing.T) {
	a := newMount(t, Config{})
	f, fh := a.create(meta.RootInode, "f")
	g, gh := a.create(meta.RootInode, "g")
	a.ok(a.send(lk(fuseproto.OpSetlk, f, fh, 1, 0, wholeFile, fuseproto.LockRead, false)))
	a.ok(a.send(lk(fuseproto.OpSetlk, g, gh, 1, 0, wholeFile, fuseproto.LockRead, false)))
	restartUnlisted(a)
	a.ok(a.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: f, Fh: fh, LockOwner: 1}))
	relock := a.send(lk(fuseproto.OpSetlk, f, fh, 1, 0, wholeFile, fuseproto.LockRead, false))
	up := a.send(lk(fuseproto.OpSetlk, g, gh, 1, 0, wholeFile, fuseproto.LockWrite, false))
	if !answered(a, up) {
		t.Fatalf("the lock on g waited behind the release parked on f")
	}
	a.ok(up)
	listInc(a)
	a.ok(relock)
	b := sessionNode(a, 8, incListed)
	if errno, _ := b.reply(b.send(lk(fuseproto.OpSetlk, f, b.open(f).Fh, 3, 0, wholeFile, fuseproto.LockWrite, false))); errno == 0 {
		t.Fatalf("two holders of f; keys %+v", lockKeys(a, f))
	}
	if errno, _ := b.reply(b.send(lk(fuseproto.OpSetlk, g, b.open(g).Fh, 3, 0, wholeFile, fuseproto.LockRead, false))); errno == 0 {
		t.Fatalf("two holders of g; keys %+v", lockKeys(a, g))
	}
}

// The parked release's Txn is refused once the table lists the incarnation: the close lets go all
// the same (a settle follows), and the relock behind it is answered and keeps the key.
func TestARelockBehindAParkedReleaseWhoseTxnIsRefusedKeepsTheKey(t *testing.T) {
	a := newMount(t, Config{})
	ino, fh := a.create(meta.RootInode, "f")
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockRead, false)))
	restartUnlisted(a)
	a.ok(a.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 1}))
	relock := a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockRead, false))
	a.held = true
	listInc(a)
	a.refuse(meta.ErrHalted, false)
	a.held = false
	a.serve()
	a.settle()
	for a.pollOnce() {
	}
	a.held = false
	a.serve()
	a.settle()
	a.ok(relock)
	if n := a.m.Pending(); n != 0 {
		t.Fatalf("%d pending", n)
	}
	b := sessionNode(a, 8, incListed)
	if errno, _ := b.reply(b.send(lk(fuseproto.OpSetlk, ino, b.open(ino).Fh, 3, 0, wholeFile, fuseproto.LockWrite, false))); errno == 0 {
		t.Fatalf("two holders; keys %+v", lockKeys(a, ino))
	}
}

// An owner's SETLKW waiting behind its parked release answers EINTR when interrupted, and the
// release still lands.
func TestASetlkwBehindAParkedReleaseIsInterruptible(t *testing.T) {
	a := newMount(t, Config{})
	ino, fh := a.create(meta.RootInode, "f")
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockRead, false)))
	restartUnlisted(a)
	a.ok(a.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 1}))
	w := a.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false))
	a.m.interrupt(w, &a.out)
	a.serve()
	a.errno(w, EINTR)
	listInc(a)
	if n := a.m.Pending(); n != 0 {
		t.Fatalf("%d pending", n)
	}
	if ks := lockKeys(a, ino); len(ks) != 0 {
		t.Fatalf("keys %+v after the release", ks)
	}
}
