package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// An open with O_CREAT and O_TRUNC of a file of no stored bytes is under way as the session ends, which takes another
// program's acknowledged write to it. The open fails EIO. It cut nothing, so the loss stays: the next fsync reports it.
func TestAnOTruncCreateThatFailsEndsNoLoss(t *testing.T) {
	h := newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("new")))
	h.keepOpeners = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"),
		Mode: uint32(meta.ModeFile | 0o644), Flags: rdwr | oTrunc})
	if len(h.openers) != 1 {
		t.Fatalf("the open asks for %d openers", len(h.openers))
	}
	h.m.SetSession(9, &h.out)
	h.serve()
	if !h.holdsLoss(ino) {
		t.Fatal("the session's end lost nothing")
	}
	h.keepOpeners = false
	h.m.OpenerDone(&h.ctx, h.openers[0].Token, &Creds{Call: h.call}, &h.out)
	h.serve()
	e, _ := h.reply(u)
	late := h.openAs(ino, rdwr).Fh
	got, _ := h.reply(h.sync(fuseproto.OpFsync, ino, late))
	t.Logf("the open answered errno %d, the fsync after it %d", e, got)
	if e != 0 && got == 0 {
		t.Errorf("the open failed with errno %d, and an fsync after it answered 0: nobody heard of the lost write but the handle of the ended session", e)
	}
}
