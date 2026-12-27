package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A dead daemon's unlock Txn can reach the metastore after its successor settled the key, served
// the resent unlock and granted another owner the same mode: a stale chunk flush is refused by
// the incarnation fence, but a lock Txn carries neither an incarnation nor a replay key, so the
// stale delete frees the key the new holder relies on and another node takes the file too.
func TestAPredecessorsLateUnlockLeavesTheSuccessorsKey(t *testing.T) {
	h, ino := lateUnlock(t, plants{})
	if ks := lockKeys(h, ino); len(ks) != 1 {
		t.Errorf("owner 2 holds the file exclusive over keys %+v", ks)
	}
	b := otherNode(h)
	b.errno(b.send(lk(fuseproto.OpSetlk, ino, b.open(ino).Fh, 3, 0, wholeFile, fuseproto.LockWrite, false)), EAGAIN)
}

// Keys that name no daemon let the late unlock free the key owner 2 holds.
func TestAKeyNamingNoDaemonIsFreedByALateUnlock(t *testing.T) {
	if h, ino := lateUnlock(t, plants{lockNoWriter: true}); len(lockKeys(h, ino)) != 0 {
		t.Error("the late unlock left the key, though it names no daemon")
	}
}

// lateUnlock has the unlock of a dead daemon, planted p as its successor is, apply once the successor gave owner 2 the lock.
func lateUnlock(t *testing.T, p plants) (*mount, uint64) {
	h := newMount(t, Config{})
	h.m.plant = p
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	hs, ls := h.m.Handles(nil), h.m.Locks(nil)
	h.held = true
	unlock := lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false)
	unlock.Unique = h.send(unlock)
	if len(h.sent) != 1 {
		t.Fatalf("the unlock sent %d Txns, want its Unlock", len(h.sent))
	}
	late := h.sent[0].Txn
	h.held = false
	h.successor(hs, ls)

	h.ok(h.resend(unlock))
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 2, 0, wholeFile, fuseproto.LockWrite, false)))
	h.apply(late)
	return h, ino
}

// A lock whose key Txn applied while its daemon died, unanswered, leaves no key once its owner
// closes the file at the successor: the daemon writes its state, which lists the file, before the
// Txn goes out, so the successor settles the key the Txn put.
//  1. A process asks for a write lock; its key Txn goes out, and the daemon writes its state if
//     that changed.
//  2. The Txn applies, and the daemon dies before its answer; a successor takes the state written.
//  3. The process closes the file.
func TestALockKeyPutAsItsDaemonDiedIsFreedAtTheClose(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.m.changed = false
	hs, ls := h.m.Handles(nil), h.m.Locks(nil)
	h.held = true
	h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false))
	if h.m.changed {
		hs, ls = h.m.Handles(nil), h.m.Locks(nil)
	}
	h.drainHeld()
	h.held = false
	h.successor(hs, ls)
	h.settle()
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 1}))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
	h.settle()
	if ks := lockKeys(h, ino); len(ks) != 0 {
		t.Fatalf("the lock's owner closed the file, and the key its dead daemon's Txn put is left: %+v", ks)
	}
}
