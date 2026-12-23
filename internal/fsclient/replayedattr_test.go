package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// unanswered sends r, whose Txn is sent once its reads are answered and which gets no answer, and returns r as sent and the Txn.
func (h *mount) unanswered(r fuseproto.Request) (fuseproto.Request, *meta.Txn) {
	h.t.Helper()
	h.held = true
	r.Unique = h.send(r)
	for len(h.sent) == 0 {
		if !h.step() {
			h.t.Fatal("no Txn was sent")
		}
	}
	h.held = false
	t := h.sent[0].Txn
	h.sent = nil
	return r, t
}

// A daemon crashes with the raise of a write into a file's hole sent, and its successor, whose own raise
// for it is answered from the replay record, takes a write past the size meanwhile: an fdatasync after
// them commits the size.
func TestAnFdatasyncAfterAReplayedRaiseCommitsTheSize(t *testing.T) {
	const last = 5 * core.ChunkSize
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, last, pattern(4)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	hs := h.m.Handles(nil)
	raises, first := h.unanswered(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Offset: 2 * core.ChunkSize, Size: 4, Data: []byte("hole")})
	h.successor(hs, nil)
	h.entry(h.lookup(meta.RootInode, "f"))
	h.ok(h.write(ino, fh, last+4, pattern(4)))
	h.held = true
	u := h.resend(raises)
	for len(h.sent) == 0 && h.step() {
	}
	if len(h.sent) != 1 {
		t.Fatalf("%d raises sent again", len(h.sent))
	}
	h.apply(first)
	h.held = false
	for h.step() {
	}
	h.ok(u)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: fh, OpFlags: fuseproto.FsyncFdatasync}))
	if a := h.attr(ino); a.Size != last+8 {
		t.Errorf("the size stored after an fdatasync that returned 0 is %d, of a file written to %d", a.Size, last+8)
	}
}
