package fsclient

import (
	"testing"

	"go.etcd.io/raft/v3"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A rename of f to B, on a volume whose names differ by more than case, whose first Txn lands late: B came, so the rename was built again over it,
// then b took its place, on which the first Txn fails for good. Once B is back the rename is done, as nothing stands against it. The record of
// that failure answers only the Txn that failed.
func TestARenameAnsweredByTheFailureOfItsFirstBuildEnds(t *testing.T) {
	h := newMount(t, Config{CaseIndex: true})
	f, _ := h.create(meta.RootInode, "f")
	o := otherNode(h)
	o.m.cfg.CaseIndex = true
	unlink := func(name string) {
		o.ok(o.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte(name)}))
	}
	h.held = true
	u := h.rename(meta.RootInode, "f", meta.RootInode, "B")
	s := h.nextTxn()
	first := copyOf(s.Txn)
	h.m.TxnDone(&h.ctx, s.Token, nil, raft.ErrProposalDropped, &h.out)
	o.create(meta.RootInode, "B")
	h.refusedAt(h.nextTxn())
	again := h.nextTxn()
	unlink("B")
	o.create(meta.RootInode, "b")
	if r := h.apply(first); r.FailedCheck < 0 || !first.Ops[r.FailedCheck].Final {
		t.Fatalf("the first Txn, late: %+v", r)
	}
	unlink("b")
	o.create(meta.RootInode, "B")
	h.answerTxn(again)
	for range 10 {
		if h.moves(); len(h.sent) == 0 {
			break
		}
		h.answerTxn(h.nextTxn())
	}
	h.ok(u)
	h.held = false
	if e := h.entry(h.lookup(meta.RootInode, "B")); e.NodeID != f {
		t.Errorf("B is file %d, want %d", e.NodeID, f)
	}
}

// A rename of f to B whose first Txn is lost on the way, refused twice as another node makes and then replaces B, and done by its third. The other
// node moves the file back, and then the first Txn arrives. The rename ran once, so it moves nothing. A failed check that left no record must
// not send the rename on under another replay ID, whose record would not stop that Txn.
func TestALateCopyOfARenameBuiltAgainDoesNotRunItTwice(t *testing.T) {
	h := newMount(t, Config{})
	f, _ := h.create(meta.RootInode, "f")
	o := otherNode(h)
	h.held = true
	u := h.rename(meta.RootInode, "f", meta.RootInode, "B")
	s := h.nextTxn()
	first := copyOf(s.Txn)
	h.m.TxnDone(&h.ctx, s.Token, nil, raft.ErrProposalDropped, &h.out)
	o.create(meta.RootInode, "B")
	h.refusedAt(h.nextTxn())
	s = h.nextTxn()
	o.ok(o.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("B")}))
	o.create(meta.RootInode, "B")
	h.refusedAt(s)
	h.answerTxn(h.nextTxn())
	h.moves()
	h.ok(u)
	o.ok(o.rename(meta.RootInode, "B", meta.RootInode, "f"))
	h.apply(first)
	if got := h.names("f"); got != f {
		t.Errorf("f is file %d after the first Txn came late, want %d", got, f)
	}
}
