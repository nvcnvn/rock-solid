package fsclient

import (
	"bytes"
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

// A daemon crashes once its chmod committed, before the answer, and its successor is answered from the
// replay record. The node then writes past the size, and another node, its clock behind, or the file
// dated in the future, truncates the file: the truncate's drain cuts that write.
func TestAWriteAfterAReplayedChmodIsCutByATruncate(t *testing.T) {
	for _, c := range []struct {
		name   string
		mtime  uint64
		behind int64
	}{{"clocks agree", 0, 0}, {"mtime in the future", 1000, 0}, {"truncating node 1 s behind", 0, 1e9}} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, pattern(1024)))
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		other := otherNode(h)
		other.entry(other.lookup(meta.RootInode, "f"))
		other.open(ino)
		if c.mtime != 0 {
			h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMtime, Mtime: c.mtime}}))
		}
		hs := h.m.Handles(nil)
		chmod, txn := h.unanswered(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o600}})
		h.apply(txn)
		h.now += 1000
		h.successor(hs, nil)
		b := h.ok(h.resend(chmod))
		if _, _, a, err := fuseproto.DecodeAttrOut(b); err != nil || a.Mode&0o777 != 0o600 {
			t.Errorf("%s: the chmod answers mode %o, %v", c.name, a.Mode, err)
		}
		if held, stored := h.m.node(ino).attr, h.attr(ino); held != stored {
			t.Errorf("%s: the node holds %+v, the owner %+v", c.name, held, stored)
		}
		h.ok(h.write(ino, fh, 1024, bytes.Repeat([]byte{0xee}, 4096)))
		other.now = h.now - c.behind
		other.resize(ino, 512)
		h.drainLosing(h.ask(ino), false)
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		if a := h.attr(ino); a.Size != 512 {
			t.Errorf("%s: the file is %d bytes long after truncate(512)", c.name, a.Size)
		}
	}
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
