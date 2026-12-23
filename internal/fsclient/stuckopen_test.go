package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// While a last RELEASE's commit waits for a pending purge, each call of cat(1) on the file on this
// node is answered: OPEN, GETATTR through the handle, READ, FLUSH, RELEASE.
func TestACatOfAFileWhoseReleaseWaitsForAPurgeIsAnswered(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := flushed(h)
	old := h.attr(ino)
	a := old
	a.Mtime, a.Size = a.Mtime+1, 0
	f := meta.FS{Volume: vol}
	if err := f.Truncate(ino, &old, &a, nil); err != nil {
		t.Fatal(err)
	}
	h.apply(&f.Txn)
	h.ok(h.write(ino, fh, 0, words(2, 0, 64)))
	h.held = true
	turn := func() {
		h.settle()
		h.chunksLand()
		h.settle()
		for range 3 {
			h.pollOnce()
		}
	}
	rel := h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh, Flags: 2})
	turn()
	if h.replied(rel) {
		t.Fatal("the RELEASE does not wait for the purge")
	}
	ofh := uint64(0)
	for _, c := range []struct {
		name string
		op   fuseproto.Opcode
	}{{"OPEN", fuseproto.OpOpen}, {"GETATTR", fuseproto.OpGetattr}, {"READ", fuseproto.OpRead}, {"FLUSH", fuseproto.OpFlush}, {"RELEASE", fuseproto.OpRelease}} {
		r := fuseproto.Request{Opcode: c.op, NodeID: ino, Fh: ofh}
		if c.op == fuseproto.OpGetattr {
			r.OpFlags = fuseproto.GetattrFh
		}
		if c.op == fuseproto.OpRead {
			r.Size = 4096
		}
		u := h.send(r)
		turn()
		if !h.replied(u) {
			t.Errorf("%s waits for the purge too", c.name)
			for _, o := range h.m.ops {
				t.Logf("  op %v unique %d step %d pending %d", o.req.Opcode, o.req.Unique, o.step, o.pending)
			}
			if c.op == fuseproto.OpOpen {
				return
			}
			continue
		}
		if c.op == fuseproto.OpOpen {
			o, err := fuseproto.DecodeOpen(h.ok(u))
			if err != nil {
				t.Fatal(err)
			}
			ofh = o.Fh
		}
	}
}
