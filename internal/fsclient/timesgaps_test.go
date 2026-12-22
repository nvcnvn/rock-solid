package fsclient

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A chmod after a write is no commit of it: the close still moves the mtime, so another node's next
// open drops its pages.
func TestACloseAfterAChmodStillMovesTheMtime(t *testing.T) {
	for _, cfg := range []Config{{}, {Grants: granted(0, 16), WriteBack: 1 << 20}} {
		h := newMount(t, cfg)
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		old := h.attr(ino).Mtime
		h.ok(h.write(ino, fh, 0, words(2, 0, 64)))
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o600}}))
		h.ok(h.sync(fuseproto.OpFlush, ino, fh))
		if a := h.attr(ino); a.Mtime <= old || a.Mode&0o777 != 0o600 {
			t.Errorf("write-back %d: mtime %d and mode %o after the close, past %d and 600 wanted", cfg.WriteBack, a.Mtime, a.Mode, old)
		}
	}
}

// opener is a process of another node each time it is called, which opens f once that node's
// attributes ran out, reads its first 8 bytes and closes it.
func opener(h *mount) func(pid uint32) []byte {
	other := otherNode(h)
	k := sim.NewMount(func() core.Tick { return 0 }, sim.NewHistory(sim.New(1, sim.DefaultSettings()), 16))
	return func(pid uint32) []byte {
		other.ctx.Now += other.m.cacheFor() + 1
		p := k.Process(pid)
		p.Open("f", 0)
		other.kernel(k, -1)
		p.Read(0, 8)
		other.kernel(k, -1)
		got := bytes.Clone(p.Data)
		p.Close()
		other.kernel(k, -1)
		return got
	}
}

// Another node that opens the file between a utimes and the close of the buffered write before it, and
// again after the close, reads the write.
func TestAnOpenAfterUtimesAndTheCloseReadsTheBufferedWrite(t *testing.T) {
	h := newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	reads := opener(h)
	reads(1)
	h.ok(h.write(ino, fh, 0, words(2, 0, 64)))
	h.ok(h.send(utimes(ino, 500)))
	reads(2)
	h.ok(h.sync(fuseproto.OpFlush, ino, fh))
	if got := reads(3); !bytes.Equal(got, words(2, 0, 8)) {
		t.Errorf("an open after the close read %x, not %x", got, words(2, 0, 8))
	}
}

// A utimes after a write past the committed size commits that size, so it waits for the purge of
// another node's truncate as the close would.
func TestAUtimesAfterAnExtendingWriteWaitsForThePurge(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, make([]byte, 100)))
	h.ok(h.sync(fuseproto.OpFlush, ino, fh))
	h.ok(h.write(ino, fh, 100, make([]byte, 50)))
	key, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
	h.apply(&meta.Txn{Ops: []meta.Op{meta.Put(key, meta.AppendPurge(nil, meta.Purge{Start: 100, End: 1}))}})
	h.held = true
	u := h.send(utimes(ino, 500))
	for range 10 {
		rs, ss := h.reads, h.sent
		h.reads, h.sent = nil, nil
		for _, rd := range rs {
			h.answerRead(rd)
		}
		for _, s := range ss {
			h.answerTxn(s)
		}
		h.serve()
	}
	if a := h.attr(ino); a.Size != 100 {
		t.Fatalf("the utimes committed size %d over a pending purge", a.Size)
	}
	h.apply(&meta.Txn{Ops: []meta.Op{meta.Delete(key)}})
	h.held = false
	for _, rd := range h.reads {
		h.answerRead(rd)
	}
	h.serve()
	h.ok(u)
	h.ok(h.sync(fuseproto.OpFlush, ino, fh))
	if a := h.attr(ino); a.Size != 150 || a.Mtime != 500 {
		t.Errorf("size %d and mtime %d after the close, 150 and 500 wanted", a.Size, a.Mtime)
	}
}

// A write acknowledged while a utimes resent after a crash reads the attributes is not covered by the
// first send, whose replay record answers: another node that read the file in between, and opens it
// again after the close, reads the write.
func TestAWriteDuringAResentUtimesReachesTheNextOpen(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.ok(h.write(ino, fh, 0, words(2, 0, 64)))
	handles := h.m.Handles(nil)
	r := utimes(ino, 500)
	r.Unique = h.send(r)
	h.ok(r.Unique)
	reads := opener(h)
	if got := reads(1); !bytes.Equal(got, words(2, 0, 8)) {
		t.Fatalf("an open after the utimes read %x", got)
	}
	h.successor(handles, nil)
	h.mtime(ino)
	h.held = true
	u := h.resend(r)
	first := h.take()
	w := h.write(ino, fh, 0, words(3, 0, 64))
	for _, rd := range h.take() {
		h.answerRead(rd)
	}
	h.serve()
	h.chunksLand()
	h.ok(w)
	h.held = false
	for _, rd := range first {
		h.answerRead(rd)
	}
	h.serve()
	h.ok(u)
	h.ok(h.sync(fuseproto.OpFlush, ino, fh))
	if got := reads(2); !bytes.Equal(got, words(3, 0, 8)) {
		t.Errorf("an open after the close read %x, not %x", got, words(3, 0, 8))
	}
}

// A link this node makes after another node wrote and set the mtime back does not take that write's
// attributes for the ones its kernel's pages came under.
func TestALockCarriesAWriteWhoseMtimeWasSetBackBeforeALinkHere(t *testing.T) {
	h, k, _, r := markedFile(t, 2)
	ino := h.m.handles[r.Fh()].ino
	r.Read(0, 8)
	h.kernel(k, -1)
	setBack(h, ino, 8)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpLink, NodeID: meta.RootInode, OldNodeID: ino, Name: []byte("g")}))
	if got, want := underLock(h, k, r), words(8, 0, 8); !bytes.Equal(got, want) {
		t.Errorf("the read under the lock returned %x, not %x", got, want)
	}
}

// A drain behind a WRITE that finds its chunk allocated once a chmod before it read the attributes, as
// another node allocated it, answers once that WRITE's bytes landed too.
func TestADrainBehindAWriteAnotherNodeAllocatedForAnswersOnceItLanded(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 3 * core.ChunkSize}}))
	other := otherNode(h)
	ofh := other.open(ino).Fh
	h.held = true
	h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o600}})
	h.write(ino, fh, core.ChunkSize, []byte("where another node writes"))
	h.m.Drain(&h.ctx, &meta.DrainAsk{Term: 1, Volume: vol, Inode: ino}, &h.out)
	h.serve()
	other.ok(other.write(ino, ofh, core.ChunkSize, []byte("first")))
	drained := func() bool {
		return slices.ContainsFunc(h.regs, func(rd Read) bool { return rd.Reg == meta.RegDrained })
	}
	for i := 0; len(h.chunks) == 0 && i < 20; i++ {
		rs, ss := h.reads, h.sent
		h.reads, h.sent = nil, nil
		for _, rd := range rs {
			h.answerRead(rd)
		}
		for _, s := range ss {
			h.answerTxn(s)
		}
		h.serve()
	}
	if len(h.chunks) != 1 || drained() {
		t.Fatalf("%d chunk writes in flight, drain answered %v", len(h.chunks), drained())
	}
	h.held = false
	h.answerChunk(h.chunks[0])
	h.serve()
	if !drained() {
		t.Fatal("no drain answer once the write landed")
	}
}
