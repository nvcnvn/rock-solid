package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// SQLite commits many times while the table lags: each EX->SH is answered at once and queues a
// settle. The settles should not pile up.
func TestSettlesDoNotPileUpWhileTheTableLags(t *testing.T) {
	a := newMount(t, Config{})
	ino, fh := a.create(meta.RootInode, "f")
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	restartUnlisted(a)
	for i := 0; i < 50; i++ {
		a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockRead, false)))
		a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	}
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockRead, false)))
	pend := a.m.Pending()
	a.txns, a.regs = nil, nil
	listInc(a)
	t.Logf("pending before listing %d, after %d, txns after listing %d", pend, a.m.Pending(), len(a.txns))
	if pend > 2 {
		t.Fatalf("%d ops pending while the table lags after 51 downgrades", pend)
	}
}

// A close of one owner leaves another owner's shared range that it held before the restart.
func TestACloseLeavingAnOwnersSharedRangeRaisesTheFloor(t *testing.T) {
	a := newMount(t, Config{})
	ino, fh := a.create(meta.RootInode, "f")
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, 99, fuseproto.LockWrite, false)))
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 2, 200, 299, fuseproto.LockRead, false)))
	restartUnlisted(a)
	a.ok(a.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 1}))
	listInc(a)
	if n := a.m.Pending(); n != 0 {
		t.Fatalf("%d pending", n)
	}
	b := sessionNode(a, 8, incUnlisted)
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, b.open(ino).Fh, 3, 0, 99, fuseproto.LockRead, false)))
	if f := heldFloor(b); f < 2 {
		t.Fatalf("floor %d", f)
	}
}

// A flock converted from exclusive to shared by its own open file.
func TestAFlockConversionToSharedRaisesTheFloor(t *testing.T) {
	a := newMount(t, Config{})
	ino, fh := a.create(meta.RootInode, "f")
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, true)))
	restartUnlisted(a)
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockRead, true)))
	listInc(a)
	if n := a.m.Pending(); n != 0 {
		t.Fatalf("%d pending", n)
	}
	b := sessionNode(a, 8, incUnlisted)
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, b.open(ino).Fh, 3, 0, wholeFile, fuseproto.LockRead, true)))
	if f := heldFloor(b); f < 2 {
		t.Fatalf("floor %d", f)
	}
}

// After a downgrade answered at once, the owner closes and locks again exclusive with SETLKW:
// it waits behind its own parked release; an interrupt fails it, and the rest drain.
func TestARelockAfterAnAnsweredDowngradeAndACloseIsInterruptible(t *testing.T) {
	a := newMount(t, Config{})
	ino, fh := a.create(meta.RootInode, "f")
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	restartUnlisted(a)
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockRead, false)))
	a.ok(a.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 1}))
	fh2 := a.open(ino).Fh
	w := a.send(lk(fuseproto.OpSetlkw, ino, fh2, 1, 0, wholeFile, fuseproto.LockWrite, false))
	if answered(a, w) {
		t.Logf("relock answered before listing")
	}
	a.m.interrupt(w, &a.out)
	a.serve()
	if e, _ := a.reply(w); e != int32(EINTR) && !answered(a, w) {
		t.Fatalf("relock neither interrupted nor answered")
	}
	listInc(a)
	if n := a.m.Pending(); n != 0 {
		t.Fatalf("%d pending after listing", n)
	}
}

// A predecessor's SETLK EX whose Txn applied but whose answer was lost: the successor's mount
// does not know the key, a kernel SH request finds it in its scan (step 1) while the table lags.
// It waits for the table and is then granted; the key ends shared, the floor raised.
func TestAStep1DowngradeOfALostAnswersKeyWaitsAndSettles(t *testing.T) {
	a := newMount(t, Config{})
	ino, fh := a.create(meta.RootInode, "f")
	a.held = true
	a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false))
	for len(a.sent) == 0 {
		if len(a.reads) == 0 {
			t.Fatalf("no read nor Txn")
		}
		rd := a.reads[0]
		a.reads = a.reads[1:]
		a.answerRead(rd)
		a.serve()
	}
	a.apply(a.sent[0].Txn)
	a.held = false
	restartUnlisted(a)
	w := a.send(lk(fuseproto.OpSetlk, ino, fh, 2, 0, wholeFile, fuseproto.LockRead, false))
	t.Logf("answered before listing: %v; pending %d", answered(a, w), a.m.Pending())
	listInc(a)
	a.ok(w)
	if n := a.m.Pending(); n != 0 {
		t.Fatalf("%d pending", n)
	}
	b := sessionNode(a, 8, incUnlisted)
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, b.open(ino).Fh, 3, 0, wholeFile, fuseproto.LockRead, false)))
	if f := heldFloor(b); f < 2 {
		t.Fatalf("floor %d", f)
	}
}

func TestAForeignKeyDowngradeWaitingIsInterruptible(t *testing.T) {
	a := newMount(t, Config{})
	ino, fh := a.create(meta.RootInode, "f")
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	a.held = true
	a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false))
	late := a.sent[0].Txn
	_ = late
	a.held = false
	hs := a.m.Handles(nil)
	a.reads, a.sent = nil, nil
	a.m = New(a.m.cfg)
	a.m.left = meta.SessionLease
	a.m.nextFh, a.m.lockVal, a.m.inc = 1<<40, []byte{2}, 2
	a.m.SetSessions(&incUnlisted)
	a.m.adopt(hs, &a.out)
	a.m.adoptLocks([]Lock{{Ino: ino}}, &a.out)
	a.serve()
	w := a.send(lk(fuseproto.OpSetlkw, ino, fh, 2, 0, wholeFile, fuseproto.LockRead, false))
	a.m.interrupt(w, &a.out)
	a.serve()
	t.Logf("after interrupt: answered %v", answered(a, w))
	if !answered(a, w) {
		t.Errorf("a SETLKW for a shared lock on a foreign adopted key, interrupted while it waits for the table, is still pending")
	}
}
