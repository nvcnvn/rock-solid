package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A READ through an adopted handle reads the file's data when the node's attributes are marked
// changed while its fetch is in flight, as a re-registration does for a node with an OPEN in
// flight: the node still holds none, and a short answer cuts the kernel's size.
func TestAReadThroughAnAdoptedHandleWhoseFetchIsOvertakenReadsTheFilesData(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("hello")))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.m = New(h.m.cfg)
	h.m.left = meta.SessionLease
	h.m.nextFh = 1 << 40
	h.m.adopt([]Handle{{Fh: fh, Ino: ino}}, &h.out)
	h.held = true
	rd := h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Size: 5})
	h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: ino})
	h.m.Reclaim(nil)
	h.held = false
	reads := h.reads
	h.reads = nil
	for _, r := range reads {
		h.answerRead(r)
		h.serve()
	}
	if got := h.ok(rd); string(got) != "hello" {
		t.Fatalf("a READ through the adopted handle answered %q, want %q", got, "hello")
	}
}
