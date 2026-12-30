package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// relocked is a mount whose daemon restarted, no session table listing it yet: processes 1 and 2 hold a file's bytes 0 and 1
// shared; 1 asks for its byte exclusive, which the store applies and answers with err; meanwhile 2 closes the file and locks its byte
// again. It returns the mount, the file's inode and 1's open file once 2 was told that it holds its lock.
func relocked(t *testing.T, err error) (a *mount, ino, fh uint64) {
	a = newMount(t, Config{})
	ino, fh = a.create(meta.RootInode, "f")
	fh2 := a.open(ino).Fh
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, 0, fuseproto.LockRead, false)))
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh2, 2, 1, 1, fuseproto.LockRead, false)))
	restartUnlisted(a)
	a.settle()
	var again uint64
	landedUnanswered(t, a, lk(fuseproto.OpSetlk, ino, fh, 1, 0, 0, fuseproto.LockWrite, false), err, func() {
		a.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh2, LockOwner: 2})
		again = a.send(lk(fuseproto.OpSetlkw, ino, fh2, 2, 1, 1, fuseproto.LockRead, false))
	})
	if !answered(a, again) {
		listInc(a)
		a.settle()
	}
	a.ok(again)
	return a, ino, fh
}

// A process that closes a file and locks it again keeps the new lock, whatever its close's own unlock waits for: no process of its
// node or of another gets one that excludes it, and once the session ends the mount refuses its writes.
func TestALockTakenAfterACloseOutlivesTheClosesUnlock(t *testing.T) {
	for _, err := range []error{meta.ErrHalted, meta.ErrMalformed} {
		a, ino, fh := relocked(t, err)
		listInc(a)
		a.settle()
		if polled(a, a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 1, 1, fuseproto.LockWrite, false))) == 0 {
			t.Errorf("%v: a process of the node locks exclusive the byte another holds shared", err)
		}

		a, ino, fh = relocked(t, err)
		listInc(a)
		a.settle()
		a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, 0, fuseproto.LockUnlock, false)))
		b := otherNode(a)
		if polled(b, b.send(lk(fuseproto.OpSetlk, ino, b.open(ino).Fh, 3, 0, wholeFile, fuseproto.LockWrite, false))) == 0 {
			t.Errorf("%v: another node locks the file exclusive beside the shared lock", err)
		}

		a, ino, fh = relocked(t, err)
		a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, 0, fuseproto.LockUnlock, false)))
		a.m.SetSession(9, &a.out)
		a.serve()
		if errno, _ := a.reply(a.send(fuseproto.Request{Opcode: fuseproto.OpMkdir, NodeID: meta.RootInode, Name: []byte("d"), Mode: 0o755})); errno != int32(EIO) {
			t.Errorf("%v: a process relies on a lock of the session the mount left, and a mkdir answers %d", err, errno)
		}
	}
}

// A process that closed the file holds nothing of it once the close returns: another process of the node that then asks for the
// bytes is not refused for them, whatever the close's own unlock waits for.
func TestAClosedFilesLockRefusesNobodyWhileItsUnlockWaits(t *testing.T) {
	a := newMount(t, Config{})
	ino, fh := a.create(meta.RootInode, "f")
	fh2 := a.open(ino).Fh
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, 0, fuseproto.LockRead, false)))
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh2, 2, 1, 1, fuseproto.LockRead, false)))
	restartUnlisted(a)
	a.settle()
	var x uint64
	landedUnanswered(t, a, lk(fuseproto.OpSetlk, ino, fh, 1, 0, 0, fuseproto.LockWrite, false), meta.ErrHalted, func() {
		a.ok(a.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh2, LockOwner: 2}))
		x = a.send(lk(fuseproto.OpSetlk, ino, fh, 3, 1, 1, fuseproto.LockWrite, false))
	})
	listInc(a)
	a.settle()
	a.ok(x)
}
