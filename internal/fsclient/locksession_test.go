package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A lock request that waits behind another through a handle of session 7 runs on once the mount
// takes session 8: its grant takes session 8's key, which the process's close through its handle
// of the left session, refused, never frees.
func TestALockWaitingAcrossASessionChangeLeavesNoKeyAtItsClose(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.held = true
	h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false))
	second := h.send(lk(fuseproto.OpSetlk, ino, fh, 2, 0, wholeFile, fuseproto.LockRead, false))
	h.m.SetSession(8, &h.out)
	h.serve()
	h.settle()
	h.held = false
	errno, _ := h.reply(second)
	h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 2})
	if ks := lockKeys(h, ino); len(ks) != 0 {
		t.Fatalf("the waiting lock answered %d under the new session, and its close left keys %+v", errno, ks)
	}
}
