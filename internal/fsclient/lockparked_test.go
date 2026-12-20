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

// Another process of the node asks for the file exclusively, non-blocking, after owner 1's close
// returned while its release parks: owner 1 holds nothing then, so GETLK names no lock and the
// SETLK is granted, and the lock keeps its key once the release lands (#292).
func TestAnotherOwnersSetlkAfterACloseIsNotRefusedByTheClosedLock(t *testing.T) {
	a := newMount(t, Config{})
	ino, fh := a.create(meta.RootInode, "f")
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockRead, false)))
	restartUnlisted(a)
	a.ok(a.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 1}))
	_, body := a.reply(a.send(lk(fuseproto.OpGetlk, ino, fh, 2, 0, wholeFile, fuseproto.LockWrite, false)))
	if typ := le.Uint32(body[16:]); typ != fuseproto.LockUnlock {
		t.Fatalf("GETLK after owner 1's close answered type %d, a lock its close let go of", typ)
	}
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 2, 0, wholeFile, fuseproto.LockWrite, false)))
	listInc(a)
	if n := a.m.Pending(); n != 0 {
		t.Fatalf("%d pending", n)
	}
	b := sessionNode(a, 8, incListed)
	if errno, _ := b.reply(b.send(lk(fuseproto.OpSetlk, ino, b.open(ino).Fh, 3, 0, wholeFile, fuseproto.LockRead, false))); errno == 0 {
		t.Fatalf("session 8 shares the file owner 2 holds exclusively; keys %+v", lockKeys(a, ino))
	}
}

// Owner 1's non-blocking relock waiting behind its own parked release answers EINTR when
// interrupted, as a signal (or SIGKILL) ends it, though it asks for the mode it held: its close let
// go of that. The release still lands.
func TestASetlkBehindItsOwnersParkedReleaseIsInterruptible(t *testing.T) {
	a := newMount(t, Config{})
	ino, fh := a.create(meta.RootInode, "f")
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockRead, false)))
	restartUnlisted(a)
	a.ok(a.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 1}))
	u := a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockRead, false))
	if answered(a, u) {
		t.Fatalf("the relock overtook its owner's release")
	}
	a.m.interrupt(u, &a.out)
	a.serve()
	a.errno(u, EINTR)
	listInc(a)
	if n := a.m.Pending(); n != 0 {
		t.Fatalf("%d pending", n)
	}
	if ks := lockKeys(a, ino); len(ks) != 0 {
		t.Fatalf("keys %+v after the release", ks)
	}
}

// Owner 2's SETLKW after owner 1's close is granted at once; owner 1's own SETLKW waits behind its
// parked release, then behind owner 2, and is granted once owner 2 lets go.
func TestAChainBehindAParkedReleaseDrains(t *testing.T) {
	a := newMount(t, Config{})
	ino, fh := a.create(meta.RootInode, "f")
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	restartUnlisted(a)
	a.ok(a.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 1}))
	a.ok(a.send(lk(fuseproto.OpSetlkw, ino, fh, 2, 0, wholeFile, fuseproto.LockWrite, false)))
	w1 := a.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false))
	listInc(a)
	if answered(a, w1) {
		t.Fatalf("owner 1 granted over owner 2")
	}
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 2, 0, wholeFile, fuseproto.LockUnlock, false)))
	for a.pollOnce() {
	}
	a.held = false
	a.serve()
	a.ok(w1)
	if n := a.m.Pending(); n != 0 {
		t.Fatalf("%d pending", n)
	}
}

// Owner 1 closes while no restart parks anything: GETLK from owner 2 while the release's Txn is
// in flight names no lock, as the close has returned.
func TestAGetlkWhileACloseReleasesInFlightNamesNoLock(t *testing.T) {
	a := newMount(t, Config{})
	ino, fh := a.create(meta.RootInode, "f")
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	a.held = true
	a.ok(a.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 1}))
	if len(a.sent) == 0 {
		t.Fatalf("no release Txn in flight")
	}
	g := a.send(lk(fuseproto.OpGetlk, ino, fh, 2, 0, wholeFile, fuseproto.LockWrite, false))
	a.held = false
	a.settle()
	a.serve()
	_, body := a.reply(g)
	if typ := le.Uint32(body[16:]); typ != fuseproto.LockUnlock {
		t.Fatalf("GETLK during owner 1's release answered type %d", typ)
	}
}

// Owner 2 takes the file exclusively beside owner 1's parked close; the release's Txn is refused
// once the table lists the incarnation: owner 2 still holds the key, and lets go of it.
func TestAGrantBesideAParkedReleaseWhoseTxnIsRefusedKeepsTheKey(t *testing.T) {
	a := newMount(t, Config{})
	ino, fh := a.create(meta.RootInode, "f")
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	restartUnlisted(a)
	a.ok(a.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 1}))
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 2, 0, wholeFile, fuseproto.LockWrite, false)))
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
	if n := a.m.Pending(); n != 0 {
		t.Fatalf("%d pending", n)
	}
	b := sessionNode(a, 8, incListed)
	bfh := b.open(ino).Fh
	if errno, _ := b.reply(b.send(lk(fuseproto.OpSetlk, ino, bfh, 3, 0, wholeFile, fuseproto.LockRead, false))); errno == 0 {
		t.Fatalf("two holders; keys %+v", lockKeys(a, ino))
	}
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 2, 0, wholeFile, fuseproto.LockUnlock, false)))
	if ks := lockKeys(a, ino); len(ks) != 0 {
		t.Fatalf("keys %+v after owner 2 let go", ks)
	}
}

// A non-blocking SETLK interrupted while its scan and Txn are in flight is granted once they
// land: no lock is lost (granted in meta, EINTR to the process) nor doubled.
func TestASetlkInterruptedInFlightKeepsWhatItGot(t *testing.T) {
	a := newMount(t, Config{})
	ino, fh := a.create(meta.RootInode, "f")
	a.held = true
	u := a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false))
	a.m.interrupt(u, &a.out)
	a.held = false
	a.settle()
	a.serve()
	a.ok(u)
	b := sessionNode(a, 8, incListed)
	if errno, _ := b.reply(b.send(lk(fuseproto.OpSetlk, ino, b.open(ino).Fh, 3, 0, wholeFile, fuseproto.LockRead, false))); errno == 0 {
		t.Fatalf("two holders; keys %+v", lockKeys(a, ino))
	}
}

// The same SETLK refused by another session's key while interrupted answers EINTR and leaves no key.
func TestASetlkInterruptedInFlightAndRefusedLeavesNoKey(t *testing.T) {
	a := newMount(t, Config{})
	ino, fh := a.create(meta.RootInode, "f")
	b := sessionNode(a, 8, incListed)
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, b.open(ino).Fh, 3, 0, wholeFile, fuseproto.LockRead, false)))
	a.held = true
	u := a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false))
	a.m.interrupt(u, &a.out)
	a.held = false
	a.settle()
	a.serve()
	for a.pollOnce() {
	}
	a.held = false
	a.serve()
	if errno, _ := a.reply(u); errno != int32(EINTR) && errno != int32(EAGAIN) {
		t.Fatalf("errno %d", errno)
	}
	if ks := sessionKeys(a, ino); len(ks) != 0 {
		t.Fatalf("keys %+v", ks)
	}
	if n := a.m.Pending(); n != 0 {
		t.Fatalf("%d pending", n)
	}
}
