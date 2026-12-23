package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
)

// pwritev2(RWF_DSYNC), and an io_uring write with the flag, through a handle opened beside an untold
// loss: the handle is direct, so the kernel sends no FSYNC after the WRITE (fuse_direct_write_iter,
// 6.18), but the WRITE carries O_DSYNC (fuse_write_flags). Its bytes must outlive a crash.
func TestReviewASynchronousWriteThroughADirectHandleIsDurable(t *testing.T) {
	h, ino, _ := losing(t)
	h.crash()
	late := h.openAs(ino, rdwr)
	if late.Flags&fuseproto.OpenDirectIO == 0 {
		t.Fatal("the late handle is not direct")
	}
	w := h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: late.Fh, Size: 3, Flags: rdwr | openDsync, Data: []byte("syn")})
	h.ok(w)
	h.crash()
	b := otherNode(h)
	if got := b.read(ino, b.open(ino).Fh, 0, 3); string(got) != "syn" {
		t.Fatalf("a crash after the acknowledged O_DSYNC WRITE left %q", got)
	}
}
