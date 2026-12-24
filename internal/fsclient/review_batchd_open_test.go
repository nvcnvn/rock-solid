package fsclient

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// The mount's last other handle of f is closed while an open(2) with O_CREAT and O_TRUNC of it reads the attributes again:
// the owner still counts the mount's open, which the CREATE is about to hand out. It passes, and fails when showable lets
// a CREATE go of the file too, which no other test notices.
func TestReviewACreateReadingItsAttributesAgainKeepsItsOpen(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 4096)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.held, h.regs = true, nil
	_, u, cut := h.cutting(ino)
	h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
	again := h.take()
	h.answerTxn(cut)
	h.serve()
	again = append(again, h.take()...)
	h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh})
	h.settle()
	h.reads = append(h.reads, again...)
	h.settle()
	h.ok(u)
	if slices.ContainsFunc(h.regs, func(rd Read) bool { return rd.Reg == meta.RegRelease }) {
		t.Error("the mount's open was deregistered while the CREATE's handle is open")
	}
}
