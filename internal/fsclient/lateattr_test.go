package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

func (h *mount) appendClose(ino uint64, off uint64, data string) {
	fh := h.open(ino).Fh
	h.ok(h.write(ino, fh, off, []byte(data)))
	h.ok(h.sync(fuseproto.OpFlush, ino, fh))
}

// sizeAnswered is the size the kernel's own GETATTR is answered with, which it reads up to.
func (h *mount) sizeAnswered(ino uint64) uint64 {
	h.t.Helper()
	_, _, a, err := fuseproto.DecodeAttrOut(h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})))
	if err != nil {
		h.t.Fatal(err)
	}
	return a.Size
}

// readAll is what a read of the whole file gives, the test's held calls dropped.
func (h *mount) readAll(ino, fh uint64) string {
	h.t.Helper()
	h.reads, h.sent, h.held = nil, nil, false
	return string(h.read(ino, fh, 0, 100))
}

func askXattr(h *mount, ino, _ uint64) { h.getxattr(ino, "user.a", 0) }

func askChmod(h *mount, ino, _ uint64) {
	h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o600}})
}

func askFsync(h *mount, ino, fh uint64) { h.sync(fuseproto.OpFsync, ino, fh) }

func askLink(h *mount, ino, _ uint64) {
	h.send(fuseproto.Request{Opcode: fuseproto.OpLink, NodeID: meta.RootInode, OldNodeID: ino, Name: []byte("g")})
}

func oldFile(t *testing.T, p plants) (h *mount, ino, fh uint64) {
	h = newMount(t, Config{})
	h.m.plant = p
	ino, fh = h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("old")))
	h.ok(h.sync(fuseproto.OpFlush, ino, fh))
	return h, ino, fh
}

// lateRead has the attribute read that ask sends served, another node append and close, and the
// kernel's own GETATTR answered with the new size, before the first read's answer arrives. It
// returns what the kernel then reads.
func lateRead(t *testing.T, p plants, ask func(h *mount, ino, fh uint64)) string {
	h, ino, fh := oldFile(t, p)
	h.m.node(ino).xUntil = 0
	h.held = true
	ask(h, ino, fh)
	if len(h.reads) == 0 {
		t.Fatal("no attribute read in flight")
	}
	rds, late := h.reads, h.scanNow(h.reads[0])
	h.reads, h.held = nil, false
	otherNode(h).appendClose(ino, 3, "new")
	if s := h.sizeAnswered(ino); s != 6 {
		t.Fatalf("the GETATTR answered size %d", s)
	}
	h.held = true
	h.m.ReadDone(&h.ctx, rds[0].Token, late, &h.out)
	for _, rd := range rds[1:] {
		h.answerRead(rd)
	}
	h.serve()
	return h.readAll(ino, fh)
}

// As TestALateReadsAttributesReplaceNoNewerOnes, of a getxattr's read.
func TestALateGetxattrsAttributesReplaceNoNewerOnes(t *testing.T) {
	if got := lateRead(t, plants{}, askXattr); got != "oldnew" {
		t.Errorf("a read after a GETATTR answered size 6 gave %q", got)
	}
}

// Planted lateReadTaken, the read ends short of the size the kernel was given.
func TestALateReadsAttributesTakenCutARead(t *testing.T) {
	if got := lateRead(t, plants{lateReadTaken: true}, askXattr); got == "oldnew" {
		t.Error("the planted bug went unseen")
	}
}

// Two attribute reads in flight at once may be served in the other order than they were sent: the
// one sent last is served before another node's close, the first after it and answered first.
func TestAReadSentLastButServedFirstReplacesNoNewerAttributes(t *testing.T) {
	h, ino, fh := oldFile(t, plants{})
	h.m.node(ino).xUntil = 0
	h.held = true
	g := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
	first := h.reads
	h.reads = nil
	askXattr(h, ino, fh)
	last, late := h.reads, h.scanNow(h.reads[0])
	h.reads, h.held = nil, false
	otherNode(h).appendClose(ino, 3, "new")
	for _, rd := range first {
		h.answerRead(rd)
	}
	h.serve()
	if _, _, a, err := fuseproto.DecodeAttrOut(h.ok(g)); err != nil || a.Size != 6 {
		t.Fatalf("the GETATTR answered size %d: %v", a.Size, err)
	}
	h.held = true
	h.m.ReadDone(&h.ctx, last[0].Token, late, &h.out)
	h.serve()
	if got := h.readAll(ino, fh); got != "oldnew" {
		t.Fatalf("a read after a GETATTR answered size 6 gave %q", got)
	}
}

// lateOwn has the Txn of the node's own that ask sends take effect, another node append and close,
// and the kernel's GETATTR answered with the new size, before the Txn's answer arrives. It returns
// what the kernel then reads.
func lateOwn(t *testing.T, p plants, ask func(h *mount, ino, fh uint64)) string {
	h, ino, fh := oldFile(t, p)
	h.ok(h.write(ino, fh, 0, []byte("OLD")))
	h.held = true
	ask(h, ino, fh)
	for len(h.sent) == 0 {
		rds := h.reads
		h.reads = nil
		for _, rd := range rds {
			h.answerRead(rd)
		}
		h.serve()
	}
	s := h.sent[0]
	r := h.apply(s.Txn)
	h.sent, h.held = nil, false
	otherNode(h).appendClose(ino, 3, "new")
	if s := h.sizeAnswered(ino); s != 6 {
		t.Fatalf("the GETATTR answered size %d", s)
	}
	h.m.TxnDone(&h.ctx, s.Token, &r, nil, &h.out)
	h.serve()
	if a, want := shown(h.m.node(ino)), h.attr(ino); a.Mode != want.Mode || a.Nlink != want.Nlink {
		t.Errorf("mode %o links %d after the answer, stored %o and %d", a.Mode, a.Nlink, want.Mode, want.Nlink)
	}
	return h.readAll(ino, fh)
}

func TestALateAnswerOfTheNodesOwnTxnReplacesNoNewerAttributes(t *testing.T) {
	for name, ask := range map[string]func(h *mount, ino, fh uint64){"fsync": askFsync, "chmod": askChmod, "link": askLink} {
		if got := lateOwn(t, plants{}, ask); got != "OLDnew" {
			t.Errorf("%s: a read after a GETATTR answered size 6 gave %q", name, got)
		}
	}
}

// Planted lateTxnTaken, the read ends short of the size the kernel was given.
func TestALateAnswerOfTheNodesOwnTxnTakenCutsARead(t *testing.T) {
	if got := lateOwn(t, plants{lateTxnTaken: true}, askFsync); got == "OLDnew" {
		t.Error("the planted bug went unseen")
	}
}

// A successor takes the first attributes it is answered, though they were read before another
// node's close, and then the newer ones.
func TestASuccessorsFirstAttributesMayBeLate(t *testing.T) {
	h, ino, fh := oldFile(t, plants{})
	h.ok(h.write(ino, fh, 0, []byte("OLD")))
	before := h.mtime(ino)
	h.now += 1234567
	hs := h.m.Handles(nil)
	h.restart()
	h.m.nextFh = 1 << 40
	h.m.adopt(hs, &h.out)
	h.held = true
	askXattr(h, ino, fh)
	rds, late := h.reads, h.scanNow(h.reads[0])
	h.reads, h.held = nil, false
	otherNode(h).appendClose(ino, 3, "new")
	h.m.ReadDone(&h.ctx, rds[0].Token, late, &h.out)
	h.serve()
	if m := shown(h.m.node(ino)).Mtime; m <= before {
		t.Errorf("the successor shows mtime %d of a write it has not committed, the kernel holds %d", m, before)
	}
	owed := shown(h.m.node(ino)).Mtime
	if s := h.sizeAnswered(ino); s != 6 {
		t.Fatalf("the GETATTR answered size %d", s)
	}
	if m := shown(h.m.node(ino)).Mtime; m == before || m == owed {
		t.Errorf("mtime %d after another node's close, shown before it", m)
	}
	if got := h.readAll(ino, fh); got != "OLDnew" {
		t.Errorf("a read after a GETATTR answered size 6 gave %q", got)
	}
}
