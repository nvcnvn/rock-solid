package fsclient

import (
	"bytes"
	"slices"
	"testing"

	"go.etcd.io/raft/v3"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A truncate goes out as a cut of the node's own uncommitted writes and its answer is lost. The copy sent after it meets
// the purge entry of another node's truncate, whose drain then drops those writes, so the call is built again, as a growth.
// The first copy, held on an old connection, lands before the growth and leaves a purge; its record answers the call. A
// write at the size waits for that purge, or it zeroes bytes an fsync covered.
func TestAWriteWaitsForThePurgeOfATruncateWhoseFirstCopyLandedLate(t *testing.T) {
	h := newMount(t, Config{})
	h.mkdir(meta.RootInode, "warm")
	ino, _ := h.beside(5).create(meta.RootInode, "f")
	a := h.attr(ino)
	a.Size = 5
	h.setAttr(ino, a)
	h.entry(h.lookup(meta.RootInode, "f"))
	fh := h.open(ino).Fh
	h.ok(h.write(ino, fh, 3, []byte("old456")))

	h.held = true
	cut := cutTo6
	cut.NodeID = ino
	cut.Unique = h.send(cut)
	// The purge entry is read before the other node's cut to 3 lands, and the attributes after it.
	if len(h.reads) != 2 {
		t.Fatalf("the truncate reads %d keys, not the attributes and the purge entry", len(h.reads))
	}
	attrs, entry := h.reads[0], h.reads[1]
	h.reads = nil
	h.answerRead(entry)
	h.cutElsewhere(ino, 3)
	h.answerRead(attrs)
	first := h.until(truncates(h, ino))
	if first.Txn == nil {
		t.Fatal("no truncate sent")
	}
	late := copyOf(first.Txn)
	h.m.TxnDone(&h.ctx, first.Token, nil, raft.ErrProposalDropped, &h.out)
	second := h.until(truncates(h, ino))
	r := h.apply(second.Txn)
	if r.FailedCheck < 0 {
		t.Fatal("the second copy landed over the other node's purge")
	}
	h.m.TxnDone(&h.ctx, second.Token, &r, nil, &h.out)
	h.serve()
	for range 5 {
		h.step()
	}
	h.m.Drain(&h.ctx, h.ask(ino), &h.out)
	h.serve()
	for range 5 {
		h.step()
	}
	h.purgeNow(ino)
	third := h.until(func(*meta.Txn) bool { return true })
	if third.Txn == nil {
		t.Fatal("the truncate is not built again")
	}
	if r := h.apply(late); r.FailedCheck != -1 || r.Replayed {
		t.Fatalf("the first copy, late: %+v", r)
	}
	if _, pending := h.purgeOf(ino); !pending {
		t.Fatal("the first copy left no purge")
	}
	r = h.apply(third.Txn)
	if !r.Replayed {
		t.Fatalf("the third copy is answered %+v, not by the first's record", r)
	}
	h.m.TxnDone(&h.ctx, third.Token, &r, nil, &h.out)
	h.until(never)
	h.ok(cut.Unique)

	w := h.write(ino, fh, 6, []byte("new"))
	for range 20 {
		h.step()
	}
	h.m.Drain(&h.ctx, h.ask(ino), &h.out)
	h.serve()
	for range 20 {
		h.step()
	}
	h.purgeNow(ino)
	for range 20 {
		h.step()
	}
	h.held = false
	h.ok(w)
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	o := otherNode(h)
	o.entry(o.lookup(meta.RootInode, "f"))
	if got := string(o.read(ino, o.open(ino).Fh, 6, 64)); got != "new" {
		t.Errorf("another node reads %q of the \"new\" that was synced", got)
	}
}

// copyOf is tx as an old connection holds it: a request builds its next Txn in the same buffers.
func copyOf(tx *meta.Txn) *meta.Txn {
	c := *tx
	c.Replay, c.Ops = bytes.Clone(tx.Replay), slices.Clone(tx.Ops)
	for i := range c.Ops {
		o := &c.Ops[i]
		o.Key, o.End, o.Value = bytes.Clone(o.Key), bytes.Clone(o.End), bytes.Clone(o.Value)
	}
	return &c
}

// cutElsewhere has another node truncate ino to size, which leaves a purge.
func (h *mount) cutElsewhere(ino, size uint64) {
	h.t.Helper()
	f, was, b := meta.FS{Volume: vol}, h.attr(ino), h.attr(ino)
	b.Size, b.Mtime, b.Ctime = size, b.Mtime+1, b.Ctime+1
	if err := f.Truncate(ino, &was, &b, nil); err != nil {
		h.t.Fatal(err)
	}
	if r := h.apply(&f.Txn); r.FailedCheck != -1 {
		h.t.Fatal(r)
	}
}

// The same of a close's commit: its first copy lands late, after another node's truncate and its drain had the commit
// built again over a later write of the node's. The record answers for the first copy alone, so an fsync after it that
// returns 0 still has that later write to commit.
func TestAnFsyncCoversAWriteBesideACloseWhoseFirstCopyLandedLate(t *testing.T) {
	h := newMount(t, Config{})
	h.mkdir(meta.RootInode, "warm")
	ino, _ := h.beside(5).create(meta.RootInode, "f")
	a := h.attr(ino)
	a.Size = 5
	h.setAttr(ino, a)
	h.entry(h.lookup(meta.RootInode, "f"))
	fh, closing := h.open(ino).Fh, h.open(ino).Fh
	h.ok(h.write(ino, fh, 3, []byte("old456")))
	a = h.attr(ino)
	a.Ctime++
	h.setAttr(ino, a) // Another node's chmod, say: the commit's first Txn fails, and it reads the attributes again.

	h.held = true
	flush := h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: closing})
	any := func(*meta.Txn) bool { return true }
	refused := h.until(any)
	r := h.apply(refused.Txn)
	if r.FailedCheck < 0 {
		t.Fatal("the commit landed over another node's change")
	}
	h.m.TxnDone(&h.ctx, refused.Token, &r, nil, &h.out)
	h.serve()
	if len(h.reads) != 2 {
		t.Fatalf("the commit reads %d keys, not the attributes and the purge entry", len(h.reads))
	}
	attrs, entry := h.reads[0], h.reads[1]
	h.reads = nil
	h.answerRead(entry)
	h.cutElsewhere(ino, 3)
	h.answerRead(attrs)
	first := h.until(any)
	if first.Txn == nil {
		t.Fatal("the commit is not built again")
	}
	late := copyOf(first.Txn)
	h.m.TxnDone(&h.ctx, first.Token, nil, raft.ErrProposalDropped, &h.out)
	second := h.until(any)
	if r = h.apply(second.Txn); r.FailedCheck < 0 {
		t.Fatal("the second copy landed over the other node's purge")
	}
	h.m.TxnDone(&h.ctx, second.Token, &r, nil, &h.out)
	h.serve()
	for range 2 {
		h.step() // Reads the attributes and the entry, and waits for the purge.
	}
	h.m.Drain(&h.ctx, h.ask(ino), &h.out)
	h.serve()
	for range 5 {
		h.step()
	}
	h.purgeNow(ino)
	polls := h.reads // The commit's poll of the purge entry, which it lets go of the file for.
	h.reads = nil
	w := h.write(ino, fh, 3, []byte("newer56789"))
	for range 10 {
		h.step()
	}
	h.ok(w)
	h.reads = polls
	third := h.until(any)
	if third.Txn == nil {
		t.Fatal("no third commit")
	}
	if r := h.apply(late); r.FailedCheck != -1 || r.Replayed {
		t.Fatalf("the first copy, late: %+v", r)
	}
	r = h.apply(third.Txn)
	if !r.Replayed {
		t.Fatalf("the third copy is answered %+v, not by the first's record", r)
	}
	h.m.TxnDone(&h.ctx, third.Token, &r, nil, &h.out)
	h.held = false
	h.until(never)
	h.ok(flush)
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	o := otherNode(h)
	o.entry(o.lookup(meta.RootInode, "f"))
	if got := string(o.read(ino, o.open(ino).Fh, 3, 64)); got != "newer56789" {
		t.Errorf("another node reads %q of the \"newer56789\" that was synced", got)
	}
}
