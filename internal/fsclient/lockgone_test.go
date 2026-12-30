package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A lock call waits for its process's close of the file as the kernel's connection goes: the lock it is then given goes with the rest,
// so another node takes the file without waiting for the session's end. Another process's shared lock keeps the key, so nothing else is asked
// of the store between the close's unlock and the grant.
func TestALockGivenAfterTheUnmountIsLetGo(t *testing.T) {
	a := newMount(t, Config{})
	ino, fh := a.create(meta.RootInode, "f")
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, 0, fuseproto.LockWrite, false)))
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, a.open(ino).Fh, 2, 1, 1, fuseproto.LockRead, false)))
	a.held = true
	a.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 1})
	a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, 0, fuseproto.LockRead, false))
	a.connectionGone()
	a.settle()
	if n := a.m.Pending(); n != 0 {
		t.Fatalf("%d in hand after the unmount", n)
	}
	if ks := lockKeys(a, ino); len(ks) != 0 {
		t.Errorf("another node waits for %+v until the session ends", ks)
	}
}
