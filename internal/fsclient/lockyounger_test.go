package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A thread waits in F_SETLKW for a lock another node excludes, while another thread of its process closes another open file of the file,
// which lets go of what the process held before. Once the other node lets go, the waiting call is given the lock, after the close returned,
// and keeps it: neither a process of its node nor another node gets one that excludes it.
func TestALockWaitedForAcrossACloseIsKept(t *testing.T) {
	for _, late := range []string{"node", "other node"} {
		a := newMount(t, Config{})
		b := otherNode(a)
		ino, fh := a.create(meta.RootInode, "f")
		fh2, bh := a.open(ino).Fh, b.open(ino).Fh
		a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 2, 0, 0, fuseproto.LockRead, false)))
		b.ok(b.send(lk(fuseproto.OpSetlk, ino, bh, 9, 0, 0, fuseproto.LockRead, false)))
		restartUnlisted(a)
		a.settle()
		a.held = true
		w := a.send(lk(fuseproto.OpSetlkw, ino, fh, 2, 0, 0, fuseproto.LockWrite, false))
		a.settle()
		a.ok(a.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh2, LockOwner: 2}))
		a.settle()
		if answered(a, w) {
			t.Fatal("given an exclusive lock beside the other node's")
		}
		b.ok(b.send(lk(fuseproto.OpSetlk, ino, bh, 9, 0, 0, fuseproto.LockUnlock, false)))
		for i := 0; i < 5 && !answered(a, w) && a.pollOnce(); i++ {
		}
		listInc(a)
		a.settle()
		for i := 0; i < 5 && !answered(a, w) && a.pollOnce(); i++ {
		}
		a.ok(w)
		a.settle()
		if late == "node" {
			if polled(a, a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, 0, fuseproto.LockWrite, false))) == 0 {
				t.Errorf("%s: another process locks exclusive what the waiting call was given exclusive", late)
			}
		} else if polled(b, b.send(lk(fuseproto.OpSetlk, ino, bh, 9, 0, 0, fuseproto.LockWrite, false))) == 0 {
			t.Errorf("%s: it locks exclusive what the waiting call was given exclusive", late)
		}
	}
}

// As above, but the close comes while the waiting call's own read of the keys is on its way, with no restart.
func TestALockWhoseKeysAreReadAcrossACloseIsKept(t *testing.T) {
	a := newMount(t, Config{})
	b := otherNode(a)
	ino, fh := a.create(meta.RootInode, "f")
	fh2, bh := a.open(ino).Fh, b.open(ino).Fh
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 2, 0, 0, fuseproto.LockRead, false)))
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, bh, 9, 0, 0, fuseproto.LockRead, false)))
	a.held = true
	w := a.send(lk(fuseproto.OpSetlkw, ino, fh, 2, 0, 0, fuseproto.LockWrite, false))
	a.ok(a.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh2, LockOwner: 2}))
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, bh, 9, 0, 0, fuseproto.LockUnlock, false)))
	a.settle()
	a.ok(w)
	if polled(b, b.send(lk(fuseproto.OpSetlk, ino, bh, 9, 0, 0, fuseproto.LockWrite, false))) == 0 {
		t.Error("another node locks exclusive what the waiting call was given exclusive")
	}
}

// As above, but the close comes once the waiting call's change of the key is on its way, which another node's lock held out until then.
func TestALockWhoseChangeIsSentAcrossACloseIsKept(t *testing.T) {
	a := newMount(t, Config{})
	b := otherNode(a)
	ino, fh := a.create(meta.RootInode, "f")
	fh2, bh := a.open(ino).Fh, b.open(ino).Fh
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 2, 0, 0, fuseproto.LockRead, false)))
	a.held = true
	w := a.send(lk(fuseproto.OpSetlkw, ino, fh, 2, 0, 0, fuseproto.LockWrite, false))
	rd := a.reads[0]
	a.reads = nil
	a.answerRead(rd)
	a.serve()
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, bh, 9, 0, 0, fuseproto.LockRead, false)))
	a.ok(a.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh2, LockOwner: 2}))
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, bh, 9, 0, 0, fuseproto.LockUnlock, false)))
	a.settle()
	a.ok(w)
	if polled(b, b.send(lk(fuseproto.OpSetlk, ino, bh, 9, 0, 0, fuseproto.LockWrite, false))) == 0 {
		t.Error("another node locks exclusive what the waiting call was given exclusive")
	}
}

// A lock call that waits behind a close's unlock, no table listing the daemon yet, ends at a signal, and at the session's end; it is no
// longer in hand once the connection is gone.
func TestALockBehindAParkedUnlockEnds(t *testing.T) {
	for _, op := range []fuseproto.Opcode{fuseproto.OpSetlk, fuseproto.OpSetlkw} {
		for _, how := range []string{"signal", "session", "gone"} {
			a := newMount(t, Config{})
			ino, fh := a.create(meta.RootInode, "f")
			fh2 := a.open(ino).Fh
			a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, 0, fuseproto.LockRead, false)))
			a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh2, 2, 1, 1, fuseproto.LockRead, false)))
			restartUnlisted(a)
			a.settle()
			var u uint64
			landedUnanswered(t, a, lk(fuseproto.OpSetlk, ino, fh, 1, 0, 0, fuseproto.LockWrite, false), meta.ErrHalted, func() {
				a.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh2, LockOwner: 2})
				u = a.send(lk(op, ino, fh2, 2, 1, 1, fuseproto.LockRead, false))
			})
			if answered(a, u) {
				t.Fatalf("%v %s: granted beside the unlock", op, how)
			}
			switch how {
			case "signal":
				a.send(fuseproto.Request{Opcode: fuseproto.OpInterrupt, Interrupted: u})
				a.errno(u, EINTR)
				listInc(a)
				a.settle()
				a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
			case "session":
				a.m.SetSession(9, &a.out)
				a.serve()
				a.settle()
				if !answered(a, u) {
					t.Errorf("%v: the session ended and the lock call waits on", op)
				}
			case "gone":
				a.connectionGone()
				a.settle()
				listInc(a)
				a.settle()
				for range 4 {
					a.pollOnce()
				}
				if n := a.m.Pending(); n != 0 || len(sessionKeys(a, ino)) != 0 {
					t.Errorf("%v: %d in hand, keys %+v after the unmount", op, n, sessionKeys(a, ino))
				}
			}
		}
	}
}

// A thread that waits for a lock of a file gets it though another of its process closes other open files of the file all the time, or locks
// and unlocks other bytes of it: each round trip to the store has one more of these come.
func TestAProcessThatLetsGoAllTheTimeGetsItsLock(t *testing.T) {
	for _, how := range []string{"closes", "unlocks"} {
		a := newMount(t, Config{})
		ino, fh := a.create(meta.RootInode, "f")
		fh2 := a.open(ino).Fh
		a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 2, 0, 0, fuseproto.LockRead, false)))
		a.held = true
		w := a.send(lk(fuseproto.OpSetlkw, ino, fh, 2, 0, 0, fuseproto.LockWrite, false))
		for i := 0; !answered(a, w); i++ {
			if i == 50 {
				t.Fatalf("%s: the call never gets its lock", how)
			}
			if how == "closes" {
				a.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh2, LockOwner: 2})
			} else {
				a.send(lk(fuseproto.OpSetlk, ino, fh2, 2, 5, 5, fuseproto.LockRead, false))
				a.send(lk(fuseproto.OpSetlk, ino, fh2, 2, 5, 5, fuseproto.LockUnlock, false))
			}
			if len(a.reads) > 0 {
				rd := a.reads[0]
				a.reads = a.reads[1:]
				a.answerRead(rd)
			} else if len(a.sent) > 0 {
				s := a.sent[0]
				a.sent = a.sent[1:]
				a.answerTxn(s)
			}
			a.serve()
		}
		a.ok(w)
	}
}

// The calls of one process on a file's bytes count in the order they were sent: an unlock that waits for the table after a restart does
// not drop the lock another thread asks for after it.
func TestALockAskedForAfterAnUnlockThatWaitsIsKept(t *testing.T) {
	a := newMount(t, Config{})
	b := otherNode(a)
	ino, fh := a.create(meta.RootInode, "f")
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 2, 0, 0, fuseproto.LockRead, false)))
	restartUnlisted(a)
	a.settle()
	u := a.send(lk(fuseproto.OpSetlk, ino, fh, 2, 0, 0, fuseproto.LockUnlock, false))
	w := a.send(lk(fuseproto.OpSetlkw, ino, fh, 2, 0, 0, fuseproto.LockRead, false))
	a.settle()
	listInc(a)
	a.settle()
	a.ok(u)
	a.ok(w)
	if polled(b, b.send(lk(fuseproto.OpSetlk, ino, b.open(ino).Fh, 9, 0, 0, fuseproto.LockWrite, false))) == 0 {
		t.Error("another node locks exclusive what the process holds shared")
	}
}

// Two processes of a node wait for locks another node excludes, and one of them closes another open file of the file. The unlock of the
// close waits behind the other process's call, which ends as the node lets go: whichever of the calls goes on first, the lock given
// after the close is kept.
func TestALockWaitedForBesideAnotherProcessAcrossACloseIsKept(t *testing.T) {
	a := newMount(t, Config{})
	b := otherNode(a)
	ino, fh := a.create(meta.RootInode, "f")
	fh2, fh3, bh := a.open(ino).Fh, a.open(ino).Fh, b.open(ino).Fh
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh2, 2, 0, 0, fuseproto.LockRead, false)))
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 1, 1, fuseproto.LockRead, false)))
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, bh, 9, 0, wholeFile, fuseproto.LockRead, false)))
	a.held = true
	v := a.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 1, 1, fuseproto.LockWrite, false))
	w := a.send(lk(fuseproto.OpSetlkw, ino, fh2, 2, 0, 0, fuseproto.LockWrite, false))
	a.ok(a.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh3, LockOwner: 2}))
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, bh, 9, 0, wholeFile, fuseproto.LockUnlock, false)))
	for i := 0; i < 5 && !(answered(a, v) && answered(a, w)); i++ {
		a.settle()
		a.pollOnce()
	}
	a.ok(v)
	a.ok(w)
	a.settle()
	if polled(a, a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, 0, fuseproto.LockWrite, false))) == 0 {
		t.Error("another process locks exclusive what the waiting call was given exclusive")
	}
}
