package fsclient

import (
	"bytes"
	"slices"
	"testing"

	"go.etcd.io/raft/v3"

	"github.com/nvcnvn/rock-solid/internal/core"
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
	var pending *meta.Purge
	if p, ok := h.purgeOf(ino); ok {
		pending = &p
	}
	if err := f.Truncate(ino, &was, &b, pending); err != nil {
		h.t.Fatal(err)
	}
	if r := h.apply(&f.Txn); r.FailedCheck != -1 {
		h.t.Fatal(r)
	}
}

// The same of a call that commits what the node wrote. A copy of its Txn, held on an old connection, lands late, after another node's truncate
// and its drain had the Txn built again over a later write of the node's. The record answers for that copy alone, so an fsync after it that
// returns 0 still has the later write to commit. The file has a hole of whole chunks, so that a write in it raises the allocation and ends below the
// size.
func TestAnFsyncCoversAWriteBesideACallWhoseFirstCopyLandedLate(t *testing.T) {
	const last = 3 * core.ChunkSize
	for name, tc := range map[string]struct {
		call fuseproto.Request
		// reads is a call that reads the attributes before its first Txn. Another, whose first fails for another node's chmod, reads them then.
		reads bool
	}{
		"close":                            {fuseproto.Request{Opcode: fuseproto.OpFlush}, false},
		"fsync":                            {fuseproto.Request{Opcode: fuseproto.OpFsync}, false},
		"write that raises the allocation": {fuseproto.Request{Opcode: fuseproto.OpWrite, Offset: core.ChunkSize, Size: 3, Data: []byte("far")}, false},
		"utimes":                           {fuseproto.Request{Opcode: fuseproto.OpSetattr, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMtime, Mtime: 5}}, true},
	} {
		t.Run(name, func(t *testing.T) {
			h := newMount(t, Config{})
			h.mkdir(meta.RootInode, "warm")
			ino, _ := h.beside(5).create(meta.RootInode, "f")
			a := h.attr(ino)
			a.Size, a.AllocEnd, a.HoleLo, a.HoleHi = last+5, 4, 1, 3
			h.setAttr(ino, a)
			h.entry(h.lookup(meta.RootInode, "f"))
			fh := h.open(ino).Fh
			tc.call.NodeID, tc.call.Fh = ino, h.open(ino).Fh
			h.ok(h.write(ino, fh, last+3, []byte("old456")))
			any := func(*meta.Txn) bool { return true }
			fails := func(s TxnSend) {
				t.Helper()
				r := h.apply(s.Txn)
				if r.FailedCheck < 0 {
					t.Fatal("the Txn landed over another node's change")
				}
				h.m.TxnDone(&h.ctx, s.Token, &r, nil, &h.out)
				h.serve()
			}
			if !tc.reads {
				a = h.attr(ino)
				a.Ctime++
				h.setAttr(ino, a)
			}
			h.held = true
			u := h.send(tc.call)
			if !tc.reads {
				fails(h.until(any))
			}
			if len(h.reads) != 2 {
				t.Fatalf("the call reads %d keys, not the attributes and the purge entry", len(h.reads))
			}
			attrs, entry := h.reads[0], h.reads[1]
			h.reads = nil
			h.answerRead(entry)
			h.cutElsewhere(ino, last+3)
			h.answerRead(attrs)
			first := h.until(any)
			if first.Txn == nil {
				t.Fatal("no Txn after the reads")
			}
			late := copyOf(first.Txn)
			h.m.TxnDone(&h.ctx, first.Token, nil, raft.ErrProposalDropped, &h.out)
			fails(h.until(any))
			for range 2 {
				h.step() // Reads the attributes and the entry, and waits for the purge.
			}
			h.m.Drain(&h.ctx, h.ask(ino), &h.out)
			h.serve()
			for range 5 {
				h.step()
			}
			h.purgeNow(ino)
			polls := h.reads // Of the purge entry, for which the call let go of the file.
			h.reads = nil
			w := h.write(ino, fh, last+3, []byte("newer56789"))
			for range 10 {
				h.step()
			}
			h.ok(w)
			h.reads = polls
			again := h.until(any)
			if again.Txn == nil {
				t.Fatal("the Txn is not built again")
			}
			if r := h.apply(late); r.FailedCheck != -1 || r.Replayed {
				t.Fatalf("the first copy, late: %+v", r)
			}
			r := h.apply(again.Txn)
			if !r.Replayed {
				t.Fatalf("the one built again is answered %+v, not by the first's record", r)
			}
			h.m.TxnDone(&h.ctx, again.Token, &r, nil, &h.out)
			h.held = false
			h.until(never)
			h.ok(u)
			h.ok(h.sync(fuseproto.OpFsync, ino, fh))
			o := otherNode(h)
			o.entry(o.lookup(meta.RootInode, "f"))
			if got := string(o.read(ino, o.open(ino).Fh, last+3, 10)); got != "newer56789" {
				t.Errorf("another node reads %q of the \"newer56789\" that was synced", got)
			}
		})
	}
}

// A truncate that was built again and lost its answer is answered from its record, and another node cut the file lower since. It still ended the
// node's claim on what it wrote before it, so a stat shows the size the file has, before any drain asks the node.
func TestATruncateBuiltAgainEndsTheNodesClaimWhenItsRecordAnswers(t *testing.T) {
	h := newMount(t, Config{})
	h.mkdir(meta.RootInode, "warm")
	ino, _ := h.beside(5).create(meta.RootInode, "f")
	a := h.attr(ino)
	a.Size, a.AllocEnd = 5, 1
	h.setAttr(ino, a)
	h.entry(h.lookup(meta.RootInode, "f"))
	fh := h.open(ino).Fh
	h.ok(h.write(ino, fh, 3, []byte("old456")))
	h.held = true
	cut := cutTo6
	cut.NodeID = ino
	cut.Unique = h.send(cut)
	refused := h.until(truncates(h, ino))
	a = h.attr(ino)
	a.Ctime++
	h.setAttr(ino, a) // Another node's chmod, say.
	h.answerTxn(refused)
	again := h.until(truncates(h, ino))
	if r := h.apply(again.Txn); r.FailedCheck != -1 {
		t.Fatalf("the truncate built again: %+v", r)
	}
	h.m.TxnDone(&h.ctx, again.Token, nil, raft.ErrProposalDropped, &h.out)
	h.cutElsewhere(ino, 3)
	h.held = false
	h.until(never)
	h.ok(cut.Unique)
	if size := h.getattrSize(ino); size != 3 {
		t.Errorf("a stat shows %d bytes of a file of 3", size)
	}
}

// Each raise of a write's lands, its answer is lost, and another node cuts the file before the write asks again, again and again. The write is
// told of no error, as it lost nothing, and an fsync covers it.
func TestAWriteWhoseRaisesAreCutBeforeTheirRecordsAnswerFailsNever(t *testing.T) {
	h := newMount(t, Config{})
	h.mkdir(meta.RootInode, "warm")
	ino, _ := h.beside(5).create(meta.RootInode, "f")
	h.entry(h.lookup(meta.RootInode, "f"))
	fh := h.open(ino).Fh
	a := h.attr(ino)
	a.Ctime++
	// Another node's chmod, say: the first raise, one of whose copies may still land, fails, and the next is built from what it reads then.
	h.setAttr(ino, a)
	h.held = true
	w := h.write(ino, fh, core.ChunkSize, []byte("new"))
	raise := func() TxnSend {
		t.Helper()
		for range 200 {
			h.serve()
			if len(h.sent) > 0 {
				s := h.sent[0]
				h.sent = h.sent[1:]
				return s
			}
			if _, pending := h.purgeOf(ino); pending {
				h.m.Drain(&h.ctx, h.ask(ino), &h.out)
				h.serve()
				for range len(h.reads) {
					h.step()
				}
				h.purgeNow(ino)
			}
			h.step()
		}
		t.Fatal("no raise")
		return TxnSend{}
	}
	h.m.TxnDone(&h.ctx, raise().Token, nil, raft.ErrProposalDropped, &h.out)
	h.answerTxn(raise())
	for range 3 {
		s := raise()
		if r := h.apply(s.Txn); r.FailedCheck != -1 {
			t.Fatalf("a raise: %+v", r)
		}
		h.m.TxnDone(&h.ctx, s.Token, nil, raft.ErrProposalDropped, &h.out)
		h.cutElsewhere(ino, 0)
		h.answerTxn(raise())
	}
	h.answerTxn(raise())
	h.held = false
	h.until(never)
	h.ok(w)
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	o := otherNode(h)
	o.entry(o.lookup(meta.RootInode, "f"))
	if got := string(o.read(ino, o.open(ino).Fh, core.ChunkSize, 3)); got != "new" {
		t.Errorf("another node reads %q of the \"new\" that was synced", got)
	}
}
