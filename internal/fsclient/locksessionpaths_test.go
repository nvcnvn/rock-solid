package fsclient

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// closeLeavesNoKey closes fh, of a session the mount left, as owner's process would (a FLUSH; the
// open file may live on in another process), and fails if a lock key of ino under session is left.
func closeLeavesNoKey(t *testing.T, h *mount, ino, fh, owner, session uint64, errno int32) {
	t.Helper()
	h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: owner})
	if ks := slices.DeleteFunc(lockKeys(h, ino), func(k meta.Key) bool { return k.Session != session }); len(ks) != 0 {
		t.Fatalf("the waiting lock answered %d under the new session, and its close left keys %+v", errno, ks)
	}
}

// Path: a SETLKW held out by another session's key polls, and its poll answers after the change.
func TestASetlkwPollingAcrossASessionChangeLeavesNoKey(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	b := otherNode(h)
	bfh := b.open(ino).Fh
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 3, 0, wholeFile, fuseproto.LockWrite, false)))
	h.held = true
	w := h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false))
	h.settle()
	h.m.SetSession(9, &h.out)
	h.serve()
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 3, 0, wholeFile, fuseproto.LockUnlock, false)))
	for h.pollOnce() {
	}
	h.held = false
	errno, _ := h.reply(w)
	closeLeavesNoKey(t, h, ino, fh, 1, 9, errno)
}

// Path: a SETLKW held out by an owner of the mount waits in the file's queue and is woken by
// another lock request of the file ending under the new session.
func TestASetlkwQueuedBehindAnOwnerAcrossASessionChangeLeavesNoKey(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	fh2 := h.open(ino).Fh
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	w := h.send(lk(fuseproto.OpSetlkw, ino, fh2, 2, 0, wholeFile, fuseproto.LockWrite, false))
	h.m.SetSession(8, &h.out)
	h.m.SetSessions(&chunkstore.SessionTable{Version: 2, Acked: 2, Next: 9, Live: []uint64{8}})
	h.serve()
	fh3 := h.open(ino).Fh
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh3, 3, 0, wholeFile, fuseproto.LockUnlock, false)))
	errno, _ := h.reply(w)
	closeLeavesNoKey(t, h, ino, fh2, 2, 8, errno)
}

// Path: a downgrade committing the file's writes first waits in the inode's queue behind its own
// FLUSH across the change.
func TestADowngradeQueuedBehindItsCommitAcrossASessionChangeLeavesNoKey(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	h.ok(h.write(ino, fh, 0, []byte("x")))
	h.held = true
	w := h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockRead, false))
	if len(h.sent)+len(h.reads)+len(h.chunks) == 0 {
		t.Fatal("the downgrade committed nothing first")
	}
	h.m.SetSession(8, &h.out)
	h.m.SetSessions(&chunkstore.SessionTable{Version: 2, Acked: 2, Next: 9, Live: []uint64{8}})
	h.serve()
	for len(h.chunks) > 0 {
		c := h.chunks[0]
		h.chunks = h.chunks[1:]
		h.answerChunk(c)
		h.serve()
	}
	h.settle()
	h.held = false
	errno, _ := h.reply(w)
	closeLeavesNoKey(t, h, ino, fh, 1, 8, errno)
}

// A SETLKW held out by an owner of the mount when the mount leaves its session is answered: the
// holder's lock is left, and its close lets go of it, but nothing wakes the waiter, whose
// (b) A downgrade granted in memory while another node holds the key gives no second owner of the
// mount a lock the other node's key refuses.
func TestAWeakenedLockLeavesTheOtherNodesKeyRefusingTheMount(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, true)))
	b := otherNode(h)
	b.m.SetSessions(&chunkstore.SessionTable{Version: 2, Acked: 2, Next: 9, Live: []uint64{8}})
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, b.open(ino).Fh, 3, 0, wholeFile, fuseproto.LockWrite, true)))
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockRead, true)))
	fh2 := h.open(ino).Fh
	h.errno(h.send(lk(fuseproto.OpSetlk, ino, fh2, 2, 0, wholeFile, fuseproto.LockRead, true)), EAGAIN)
	h.errno(h.send(lk(fuseproto.OpSetlk, ino, fh2, 2, 0, wholeFile, fuseproto.LockWrite, true)), EAGAIN)
	h.m.SetSession(9, &h.out)
	h.serve()
	h.errno(h.write(ino, fh2, 0, []byte("x")), EIO)
}

// (b) A partial fcntl downgrade granted in memory splits the owner's range, and the mount keeps
// each part as left in its own mode; unlocking the whole range lets go of all of them.
func TestAPartialDowngradeWithoutTheKeySplitsTheLeftLock(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, 99, fuseproto.LockWrite, false)))
	b := otherNode(h)
	b.m.SetSessions(&chunkstore.SessionTable{Version: 2, Acked: 2, Next: 9, Live: []uint64{8}})
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, b.open(ino).Fh, 3, 0, wholeFile, fuseproto.LockWrite, false)))
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 10, 19, fuseproto.LockRead, false)))
	h.m.SetSession(9, &h.out)
	h.serve()
	modes := map[uint64]byte{}
	for _, l := range h.m.leftLocks {
		modes[l.Start] = l.Mode
	}
	if len(modes) != 3 || modes[0] != meta.LockExclusive || modes[10] != meta.LockShared || modes[20] != meta.LockExclusive {
		t.Fatalf("left locks %+v", h.m.leftLocks)
	}
	h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, 99, fuseproto.LockUnlock, false))
	if len(h.m.leftLocks) != 0 {
		t.Fatalf("left locks %+v", h.m.leftLocks)
	}
}

// (b, ponytail) A downgrade over two adjacent ranges its owner holds is refused without the key,

// A lock its predecessor granted, whose answer the crash cut, is kept as left though its resend
// fails EIO at a session change: the successor cannot tell it from a lock its process held before
// the request and relies on. The mount changes nothing until that process closes the file, and
// then serves changes again.
func TestALeftLockWhoseResendFailedHoldsTheMountsChangesUntilItsClose(t *testing.T) {
	for _, relock := range []bool{false, true} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "f")
		other, _ := h.create(meta.RootInode, "g")
		if relock {
			h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
		}
		req := lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)
		h.ok(h.send(req))
		h.held = true
		h.successor(h.m.Handles(nil), h.m.Locks(nil))
		h.replies = nil
		req.Unique = h.unique | fuseproto.UniqueResend
		h.now++
		h.m.Request(&h.ctx, h.now, &req, &h.out)
		h.serve()
		h.m.SetSession(9, &h.out)
		h.held = false
		h.settle()
		h.errno(req.Unique, EIO)

		gfh := h.open(other).Fh
		w := fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: other, Fh: gfh, Size: 4, Data: []byte("abcd")}
		h.errno(h.send(w), EIO)
		h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 1}), EIO)
		h.ok(h.send(w))
	}
}
