package fsclient

import (
	"slices"
	"testing"

	"go.etcd.io/raft/v3"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// lateSize is where the last chunk of the file of twiceBuilt starts.
const lateSize = 3 * core.ChunkSize

// moves answers what h holds, but its Txns and its polls of a purge entry, until it holds nothing else.
func (h *mount) moves() {
	h.t.Helper()
	var polls []Read
	for range 1000 {
		h.serve()
		polls = append(polls, slices.DeleteFunc(slices.Clone(h.reads), func(rd Read) bool { return !rd.Poll })...)
		h.reads = slices.DeleteFunc(h.reads, func(rd Read) bool { return rd.Poll })
		h.openersNow()
		sent := h.sent
		h.sent = nil
		more := h.step()
		h.sent = append(sent, h.sent...)
		if !more {
			h.reads = polls
			return
		}
	}
	h.t.Fatal("the machine never rests")
}

// openersNow answers the openers h holds.
func (h *mount) openersNow() {
	for _, p := range h.openers {
		h.m.OpenerDone(&h.ctx, p.Token, &Creds{Override: true, Call: h.call}, &h.out)
	}
	h.openers = nil
	h.serve()
}

// nextTxn answers what h holds until it holds a Txn, which it returns.
func (h *mount) nextTxn() TxnSend {
	h.t.Helper()
	h.moves()
	for range 50 {
		if len(h.sent) > 0 {
			s := h.sent[0]
			h.sent = h.sent[1:]
			return s
		}
		polls := h.reads
		h.reads = nil
		for _, rd := range polls {
			h.answerRead(rd)
		}
		h.moves()
	}
	h.t.Fatal("no Txn")
	return TxnSend{}
}

// refusedAt has the store refuse s.
func (h *mount) refusedAt(s TxnSend) {
	h.t.Helper()
	r := h.apply(s.Txn)
	if r.FailedCheck < 0 {
		h.t.Fatal("the Txn landed over another node's change")
	}
	h.m.TxnDone(&h.ctx, s.Token, &r, nil, &h.out)
	h.serve()
}

// drainsAndPurges has h drain ino, whose purge then runs.
func (h *mount) drainsAndPurges(ino uint64) {
	h.t.Helper()
	h.m.Drain(&h.ctx, h.ask(ino), &h.out)
	h.moves()
	h.purgeNow(ino)
}

// lateFile is a file "f" of three chunks and 5 bytes, whose chunks 1 and 2 are a hole, so that a write in them raises the allocation below the size.
func lateFile(t *testing.T) (h *mount, ino, fh uint64) {
	h = newMountOn(t, Config{}, sim.NewPool(4<<20, 1<<16))
	h.mkdir(meta.RootInode, "warm")
	ino, _ = h.beside(5).create(meta.RootInode, "f")
	a := h.attr(ino)
	a.Size, a.AllocEnd, a.HoleLo, a.HoleHi = lateSize+5, 4, 1, 3
	h.setAttr(ino, a)
	h.entry(h.lookup(meta.RootInode, "f"))
	return h, ino, h.open(ino).Fh
}

// cutPastItsPurge has another node truncate ino to 3 bytes past the third chunk between the held call's read of its purge entry and that of its
// attributes, so that the store refuses the call's next Txn, and the one after waits for the purge.
func (h *mount) cutPastItsPurge(ino uint64) {
	h.t.Helper()
	entry := -1
	for entry < 0 {
		entry = slices.IndexFunc(h.reads, func(rd Read) bool {
			var k meta.Key
			return meta.DecodeKey(rd.Start, &k) == nil && k.Tag == meta.SlotPurge
		})
		if h.openersNow(); entry < 0 && !h.step() {
			h.t.Fatal("the call does not read the purge entry")
		}
	}
	reads := h.reads
	h.reads = nil
	h.answerRead(reads[entry])
	h.cutElsewhere(ino, lateSize+3)
	for i, rd := range reads {
		if i != entry {
			h.answerRead(rd)
		}
	}
}

// builtTwice sends q, whose first Txn it returns as an old connection holds it, not landed. The copy sent after it met the purge entry of another
// node's truncate to 3 bytes past the third chunk, read before it by q, whose attributes were read after, so q is built again once the purge ran,
// for which it waits when builtTwice returns. A call that reads neither before its first Txn (warm) has another refused for a chmod first.
func (h *mount) builtTwice(ino uint64, q fuseproto.Request, warm bool) (unique uint64, first *meta.Txn) {
	h.t.Helper()
	if warm {
		a := h.attr(ino)
		a.Ctime++
		h.setAttr(ino, a)
	}
	h.held = true
	unique = h.send(q)
	if warm {
		h.refusedAt(h.nextTxn())
	}
	h.cutPastItsPurge(ino)
	s := h.nextTxn()
	first = copyOf(s.Txn)
	h.m.TxnDone(&h.ctx, s.Token, nil, raft.ErrProposalDropped, &h.out)
	h.refusedAt(h.nextTxn())
	return unique, first
}

// builtThrice is builtTwice of a q built once more before: its first Txn is lost and never lands, and a copy of it is refused for another node's
// change. It returns the second.
func (h *mount) builtThrice(ino uint64, q fuseproto.Request) (unique uint64, second *meta.Txn) {
	h.t.Helper()
	h.held = true
	unique = h.send(q)
	s := h.nextTxn()
	h.m.TxnDone(&h.ctx, s.Token, nil, raft.ErrProposalDropped, &h.out)
	a := h.attr(ino)
	a.Ctime++
	if q.Opcode == fuseproto.OpFsync || q.Opcode == fuseproto.OpFlush {
		a.Size++ // A commit inside the file compares the size alone.
	}
	h.setAttr(ino, a)
	h.refusedAt(h.nextTxn())
	h.cutPastItsPurge(ino)
	s = h.nextTxn()
	second = copyOf(s.Txn)
	h.m.TxnDone(&h.ctx, s.Token, nil, raft.ErrProposalDropped, &h.out)
	h.refusedAt(h.nextTxn())
	return unique, second
}

// Each call that sets or grows a file's size, or raises its allocation, built again after another node's truncate while its first copy, held on an
// old connection, lands late. The node wrote meanwhile, and its fsync returns 0, so another node reads that write. The write came before the first
// copy landed, or after it and another truncate.
func TestAnFsyncCoversAWriteBesideACallThatSetsASizeWhoseFirstCopyLandedLate(t *testing.T) {
	size := func(valid uint32) fuseproto.Request {
		return fuseproto.Request{Opcode: fuseproto.OpSetattr, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize | valid, Size: lateSize + 8}}
	}
	far := []byte("far")
	for name, tc := range map[string]struct {
		q    fuseproto.Request
		warm bool
		// cuts is a call that may come after the write, which it then cuts.
		cuts bool
	}{
		"fallocate":            {q: fuseproto.Request{Opcode: fuseproto.OpFallocate, Length: lateSize + 8}},
		"zero range":           {q: fuseproto.Request{Opcode: fuseproto.OpFallocate, OpFlags: fuseproto.FallocZeroRange, Offset: lateSize + 5, Length: 3}},
		"zero range over data": {q: fuseproto.Request{Opcode: fuseproto.OpFallocate, OpFlags: fuseproto.FallocZeroRange, Length: lateSize + 8}},
		"truncate":             {q: size(0), cuts: true},
		"ftruncate":            {q: size(fuseproto.AttrFh), cuts: true},
		"truncate and utimes":  {q: size(fuseproto.AttrMtime), cuts: true},
		"raise":                {q: fuseproto.Request{Opcode: fuseproto.OpWrite, Offset: core.ChunkSize, Size: 3, Data: far}, warm: true},
		"copy":                 {q: fuseproto.Request{Opcode: fuseproto.OpCopyFileRange, OutOffset: core.ChunkSize, Length: 3}, warm: true},
		"close":                {q: fuseproto.Request{Opcode: fuseproto.OpFlush}, warm: true},
		"fsync":                {q: fuseproto.Request{Opcode: fuseproto.OpFsync}, warm: true},
	} {
		for _, order := range []string{"write, first copy", "first copy, cut, write", "write"} {
			if tc.cuts && order == "write, first copy" {
				continue
			}
			t.Run(name+"/"+order, func(t *testing.T) {
				h, ino, fh := lateFile(t)
				q := tc.q
				q.NodeID, q.Fh, q.Setattr.Fh = ino, h.open(ino).Fh, fh
				if q.Opcode == fuseproto.OpCopyFileRange {
					src, sfh := h.create(meta.RootInode, "source")
					h.ok(h.write(src, sfh, 0, far))
					h.ok(h.sync(fuseproto.OpFsync, src, sfh))
					q.NodeID, q.Fh, q.OutNodeID, q.OutFh = src, sfh, ino, fh
				}
				if tc.warm {
					h.ok(h.write(ino, fh, lateSize+3, []byte("old456")))
				}
				u, first := h.builtTwice(ino, q, tc.warm)
				h.moves()
				h.drainsAndPurges(ino)
				at := uint64(lateSize + 3)
				lands := func() {
					t.Helper()
					if r := h.apply(first); r.FailedCheck != -1 || r.Replayed {
						t.Fatalf("the first copy, late: %+v", r)
					}
				}
				if order == "first copy, cut, write" {
					lands()
					at = 1 // It cuts what a raise added too.
					h.cutElsewhere(ino, at)
					h.drainsAndPurges(ino)
				}
				w := h.write(ino, fh, at, []byte("newer56789"))
				h.moves()
				h.ok(w)
				if order == "write, first copy" {
					lands()
				}
				again := h.nextTxn()
				r := h.apply(again.Txn)
				if r.Replayed != (order != "write") {
					t.Fatalf("the Txn built again is answered %+v", r)
				}
				h.m.TxnDone(&h.ctx, again.Token, &r, nil, &h.out)
				h.held = false
				h.until(never)
				h.ok(u)
				h.ok(h.sync(fuseproto.OpFsync, ino, fh))
				want := "newer56789"
				if tc.cuts && order == "write" {
					want = want[:lateSize+8-at]
				}
				o := otherNode(h)
				o.entry(o.lookup(meta.RootInode, "f"))
				if got := string(o.read(ino, o.open(ino).Fh, at, 10)); got != want {
					t.Errorf("another node reads %q of the %q that was synced", got, want)
				}
			})
		}
	}
}

// A truncate to below what another node's truncate left keeps the file while it is built again, so the file's drain and its purge wait for it, and
// its first copy, which the pending purge refuses, lands never. An fsync covers what the node writes next.
func TestAFirstCopyOfATruncateBelowAnothersLandsNever(t *testing.T) {
	for name, q := range map[string]fuseproto.Request{
		"truncate": {Opcode: fuseproto.OpSetattr, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize}},
		"open":     truncOpen,
	} {
		t.Run(name, func(t *testing.T) {
			h, ino, fh := lateFile(t)
			h.create(meta.RootInode, "warm file") // It draws the numbers that a CREATE's file may get.
			if q.Opcode == fuseproto.OpSetattr {
				q.NodeID = ino
			}
			u, first := h.builtTwice(ino, q, q.Opcode == fuseproto.OpCreate)
			again := h.nextTxn()
			h.m.Drain(&h.ctx, h.ask(ino), &h.out)
			h.moves()
			if slices.ContainsFunc(h.regs, func(rd Read) bool { return rd.Reg == meta.RegDrained }) {
				t.Fatal("the node drained the file while its truncate was on its way")
			}
			if r := h.apply(first); r.FailedCheck < 0 {
				t.Fatalf("the first copy, late: %+v", r)
			}
			h.answerTxn(again)
			h.moves()
			h.purgeNow(ino)
			h.held = false
			h.until(never)
			h.ok(u)
			h.ok(h.write(ino, fh, 0, []byte("newer56789")))
			h.ok(h.sync(fuseproto.OpFsync, ino, fh))
			o := otherNode(h)
			o.entry(o.lookup(meta.RootInode, "f"))
			if got := string(o.read(ino, o.open(ino).Fh, 0, 64)); got != "newer56789" {
				t.Errorf("another node reads %q of the \"newer56789\" that was synced", got)
			}
		})
	}
}

// A write into a hole raises the allocation, which stores the size of an earlier append with it. That answer is lost, so its record answers. Another
// node then cuts the file, and a stat here shows the size it has, however often the raise was built: once, again after another node's chmod, or
// again while a copy of the first was out, so that the record may be of either.
func TestARaiseAnsweredByItsRecordEndsTheClaimItStored(t *testing.T) {
	for name, tc := range map[string]struct{ refused, copied bool }{
		"built once":                {},
		"built again":               {refused: true},
		"built again beside a copy": {refused: true, copied: true},
	} {
		t.Run(name, func(t *testing.T) {
			h, ino, fh := lateFile(t)
			h.ok(h.write(ino, fh, lateSize+3, []byte("old456")))
			if tc.refused {
				a := h.attr(ino)
				a.Ctime++
				h.setAttr(ino, a)
			}
			h.held = true
			w := h.write(ino, fh, core.ChunkSize, []byte("far"))
			lost := func() TxnSend {
				t.Helper()
				h.m.TxnDone(&h.ctx, h.nextTxn().Token, nil, raft.ErrProposalDropped, &h.out)
				return h.nextTxn()
			}
			if tc.copied {
				h.refusedAt(lost())
			} else if tc.refused {
				h.refusedAt(h.nextTxn())
			}
			s := h.nextTxn()
			if r := h.apply(s.Txn); r.FailedCheck != -1 || h.attr(ino).Size != lateSize+9 {
				t.Fatalf("the raise: %+v, size %d", r, h.attr(ino).Size-lateSize)
			}
			h.sent = append(h.sent, s)
			h.answerTxn(lost())
			h.moves()
			h.held = false
			h.ok(w)
			h.cutElsewhere(ino, lateSize+1)
			if size := h.getattrSize(ino); size != lateSize+1 {
				t.Errorf("a stat shows %d bytes past the third chunk of a file with 1", size-lateSize)
			}
		})
	}
}
