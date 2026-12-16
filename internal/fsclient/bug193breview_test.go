package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A resent OPEN that a successor answers with direct I/O, where its predecessor's answer, which
// the kernel never took, was cached, changes the handle's mark: the state is rewritten before the
// reply, so a crash after it leaves a state whose handle is direct, as the kernel holds it.
func TestReviewBug193bAResentOpenAnsweredDirectRewritesTheState(t *testing.T) {
	h := newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, sim.PageSize)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.ok(h.write(ino, fh, sim.PageSize, words(2, 0, 64)))
	r := h.open(ino)
	if r.Flags&fuseproto.OpenDirectIO != 0 {
		t.Fatalf("the predecessor's open answered direct before any loss: %+v", r)
	}
	u := h.unique
	h.successor(h.m.Handles(nil), nil)
	h.m.changed = false
	h.m.Request(&h.ctx, h.now, &fuseproto.Request{Opcode: fuseproto.OpOpen, Unique: u | fuseproto.UniqueResend, NodeID: ino}, &h.out)
	h.serve()
	o, err := fuseproto.DecodeOpen(h.ok(u | fuseproto.UniqueResend))
	if err != nil || o.Fh != r.Fh || o.Flags&fuseproto.OpenDirectIO == 0 {
		t.Fatalf("the resent OPEN beside the adopted loss answered %+v, %v, want handle %d direct", o, err, r.Fh)
	}
	for _, a := range h.m.Handles(nil) {
		if a.Fh == r.Fh && a.Direct && !h.m.changed {
			t.Fatalf("handle %d turned direct with its reply, but the state is not rewritten before it: a crash then adopts it cached", r.Fh)
		}
	}
}
