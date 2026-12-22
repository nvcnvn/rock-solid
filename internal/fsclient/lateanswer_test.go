package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// lateAnswer holds the attribute read that ask sends, lets another node append and close, and has
// the kernel fetch the attributes afresh before the held read's older answer arrives. The kernel
// then reads the file to the size it was told.
func lateAnswer(t *testing.T, ask func(h *mount, ino, fh uint64)) {
	t.Skip("#397: an attribute answer that arrives late replaces a newer one")
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("old")))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.held = true
	ask(h, ino, fh)
	if len(h.reads) == 0 {
		t.Fatal("no attribute read in flight")
	}
	late, rds := h.scanNow(h.reads[0]), h.reads
	h.reads, h.held = nil, false

	b := otherNode(h)
	bfh := b.open(ino).Fh
	b.ok(b.write(ino, bfh, 3, []byte("new")))
	b.ok(b.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: bfh}))

	if _, _, a, err := fuseproto.DecodeAttrOut(h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}))); err != nil || a.Size != 6 {
		t.Fatalf("the fresh GETATTR answered size %d: %v", a.Size, err)
	}
	h.held = true
	h.m.ReadDone(&h.ctx, rds[0].Token, late, &h.out)
	for _, rd := range rds[1:] {
		h.answerRead(rd)
	}
	h.serve()
	h.reads, h.sent = nil, nil
	h.held = false
	if got := h.read(ino, fh, 0, 100); string(got) != "oldnew" {
		t.Fatalf("a read after a GETATTR answered size 6 gave %q", got)
	}
}

func TestALateReadsAttributesReplaceNoNewerOnes(t *testing.T) {
	lateAnswer(t, func(h *mount, ino, fh uint64) {
		h.m.Leased(&h.ctx, &h.out)
		h.serve()
		h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Size: 100})
	})
}

func TestALateSetattrsAttributesReplaceNoNewerOnes(t *testing.T) {
	lateAnswer(t, func(h *mount, ino, fh uint64) {
		h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o600}})
	})
}
