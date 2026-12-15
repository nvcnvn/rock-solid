package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A SETLKW through a handle the mount opened under its new session, queued behind a lock request
// of the left session whose scan is in flight at the change, is granted once that request fails,
// and takes the new session's key.
func TestANewSessionsSetlkwQueuedBehindALeftRequestIsGranted(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.held = true
	left := h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false))
	h.held = false
	h.m.SetSession(8, &h.out)
	h.serve()
	fh2 := h.open(ino).Fh
	w := h.send(lk(fuseproto.OpSetlkw, ino, fh2, 2, 0, wholeFile, fuseproto.LockWrite, false))
	h.settle()
	h.errno(left, EIO)
	h.ok(w)
	if ks := lockKeys(h, ino); len(ks) != 1 || ks[0].Session != 8 || ks[0].Mode != meta.LockExclusive {
		t.Fatalf("keys %+v", ks)
	}
}

// A SETLKW held out by an owner when the mount leaves its session is answered EIO by the change
// itself, before any scan: it reads no key under either session.
func TestASetlkwHeldOutByAnOwnerIsAnsweredAtTheChange(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	fh2 := h.open(ino).Fh
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	w := h.send(lk(fuseproto.OpSetlkw, ino, fh2, 2, 0, wholeFile, fuseproto.LockWrite, false))
	h.held = true
	h.m.SetSession(8, &h.out)
	h.serve()
	if !h.replied(w) || len(h.reads)+len(h.sent) != 0 {
		t.Fatalf("answered %v, %d reads and %d Txns in flight", h.replied(w), len(h.reads), len(h.sent))
	}
	h.errno(w, EIO)
}

// downgradeWithoutKey has owner 1 hold ranges of a file, another node take its exclusive key once
// session 7 is dead in its table, then sends owner 1's request for [start, end] of typ.
func downgradeWithoutKey(t *testing.T, held []fuseproto.Lock, start, end uint64, typ uint32) (*mount, uint64) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	for _, r := range held {
		h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, r.Start, r.End, r.Type, false)))
	}
	b := otherNode(h)
	b.m.SetSessions(&chunkstore.SessionTable{Version: 2, Acked: 2, Next: 9, Live: []uint64{8}})
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, b.open(ino).Fh, 3, 0, wholeFile, fuseproto.LockWrite, false)))
	return h, h.send(lk(fuseproto.OpSetlk, ino, fh, 1, start, end, typ, false))
}

// A request naming a byte between its owner's ranges asks for a lock it does not hold: refused.
func TestADowngradeOverAGapWithoutTheKeyIsRefused(t *testing.T) {
	h, u := downgradeWithoutKey(t, []fuseproto.Lock{{Start: 0, End: 9, Type: fuseproto.LockWrite}, {Start: 11, End: 19, Type: fuseproto.LockWrite}}, 0, 19, fuseproto.LockRead)
	h.errno(u, EAGAIN)
	if h.m.LocksRefused() != 1 {
		t.Fatalf("LocksRefused %d", h.m.LocksRefused())
	}
}

// A request reaching past its owner's last range asks for bytes it does not hold: refused.
func TestADowngradePastTheHeldRangesWithoutTheKeyIsRefused(t *testing.T) {
	h, u := downgradeWithoutKey(t, []fuseproto.Lock{{Start: 0, End: 99, Type: fuseproto.LockWrite}}, 0, wholeFile, fuseproto.LockRead)
	h.errno(u, EAGAIN)
}

// An upgrade of a shared range its owner holds is refused without the key.
func TestAnUpgradeWithoutTheKeyIsRefused(t *testing.T) {
	h, u := downgradeWithoutKey(t, []fuseproto.Lock{{Start: 0, End: 9, Type: fuseproto.LockRead}}, 0, 9, fuseproto.LockWrite)
	h.errno(u, EAGAIN)
}

// A range the owner holds wholly before the request, with a gap and a weaker mode, does not stop
// a downgrade of the range that covers it, and a weakened request is not counted refused.
func TestADowngradeAfterAnEarlierRangeWithoutTheKeyWeakens(t *testing.T) {
	h, u := downgradeWithoutKey(t, []fuseproto.Lock{{Start: 0, End: 5, Type: fuseproto.LockRead}, {Start: 10, End: 19, Type: fuseproto.LockWrite}}, 10, 19, fuseproto.LockRead)
	h.ok(u)
	if h.m.LocksRefused() != 0 {
		t.Fatalf("LocksRefused %d", h.m.LocksRefused())
	}
}

// Ranges taken in reverse order weaken as sorted ones do.
func TestADowngradeOverRangesTakenOutOfOrderWithoutTheKeyWeakens(t *testing.T) {
	h, u := downgradeWithoutKey(t, []fuseproto.Lock{{Start: 10, End: 19, Type: fuseproto.LockWrite}, {Start: 0, End: 9, Type: fuseproto.LockWrite}}, 0, 19, fuseproto.LockRead)
	h.ok(u)
}

// A lock to the end of the file weakens over its whole length.
func TestADowngradeOfAWholeFileLocksTailWithoutTheKeyWeakens(t *testing.T) {
	h, u := downgradeWithoutKey(t, []fuseproto.Lock{{Start: 0, End: 99, Type: fuseproto.LockRead}, {Start: 100, End: wholeFile, Type: fuseproto.LockWrite}}, 100, wholeFile, fuseproto.LockRead)
	h.ok(u)
}

// The same SETLKW, its scans answered after the change, leaves no key under either session.
func TestASetlkwHeldOutByAnOwnerLeavesNoKeyAfterTheChange(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	fh2 := h.open(ino).Fh
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	w := h.send(lk(fuseproto.OpSetlkw, ino, fh2, 2, 0, wholeFile, fuseproto.LockWrite, false))
	h.held = true
	h.m.SetSession(8, &h.out)
	h.serve()
	h.settle()
	h.held = false
	h.errno(w, EIO)
	if ks := lockKeys(h, ino); len(ks) != 1 || ks[0].Session != 7 {
		t.Fatalf("keys %+v", ks)
	}
}

// A SETLKW that lowers the session's key, a whole file's F_RDLCK by the owner of one exclusive
// byte, whose Txn applied before the daemon stopped unanswered, cannot fail once another node took
// the shared key it left: interrupted while it waits behind the successor's settling, it is
// granted, and the owner's later F_WRLCK of the byte is refused beside the other node's lock (#222).
func TestAnInterruptedResendOfAnAppliedDowngradeIsGranted(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 1, 1, fuseproto.LockWrite, false)))
	hs, ls := h.m.Handles(nil), h.m.Locks(nil)
	h.held = true
	req := lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockRead, false)
	req.Unique = h.send(req)
	h.drainHeld()
	b := otherNode(h)
	b.held = false
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, b.open(ino).Fh, 3, 0, wholeFile, fuseproto.LockRead, false)))

	h.successor(hs, ls)
	u := h.resend(req)
	h.send(fuseproto.Request{Opcode: fuseproto.OpInterrupt, Interrupted: u})
	h.settle()
	h.held = false
	h.ok(u)
	h.errno(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 1, 1, fuseproto.LockWrite, false)), EAGAIN)
}

// A SETLKW that would lower the session's key, refused because the fence freed the key and another
// node took it exclusive, polls that node's key like any SETLKW, and an interrupt still ends it at
// its next look with EINTR: uninterruptible covers the judgment before the request runs, not a
// wait on another session.
func TestAnInterruptedDowngradeHeldOutByAnotherSessionsKeyAnswersEINTR(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 1, 1, fuseproto.LockWrite, false)))
	hs, ls := h.m.Handles(nil), h.m.Locks(nil)
	b := otherNode(h)
	b.m.SetSessions(&chunkstore.SessionTable{Version: 2, Acked: 2, Next: 9, Live: []uint64{8}})
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, b.open(ino).Fh, 3, 0, wholeFile, fuseproto.LockWrite, false)))
	h.successor(hs, ls)
	h.settle()
	h.held = true
	req := lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockRead, false)
	u := h.send(req)
	h.settle()
	if !h.m.fileLocks(ino, 0, false).uninterruptible(&req) {
		t.Fatal("the downgrade is not judged uninterruptible")
	}
	h.send(fuseproto.Request{Opcode: fuseproto.OpInterrupt, Interrupted: u})
	if !h.pollOnce() {
		t.Fatal("the SETLKW does not poll the other node's key")
	}
	h.errno(u, EINTR)
}
