package fsclient

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A last close whose commit fails, as its flush's did, takes the node's writes past the size with
// it: the owner drains only the mounts that have the file open, so a commit under a later open could
// claim bytes a truncate's purge zeroed meanwhile.
func TestALastCloseEndsTheClaimOfAFailedFlush(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("before")))
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh})
	h.held = false
	for _, s := range h.sent {
		h.m.TxnDone(&h.ctx, s.Token, nil, meta.ErrFenced, &h.out)
	}
	h.serve()
	h.errno(u, EIO)
	h.replies = nil
	h.held = true
	u = h.sync(fuseproto.OpRelease, ino, fh)
	h.refuse(meta.ErrHalted, false)
	h.finish()
	h.ok(u)
	if !h.invalidated(ino) {
		t.Fatal("the last close left the kernel a size counting the writes it dropped")
	}
	fh2 := h.open(ino).Fh
	h.errno(h.sync(fuseproto.OpFsync, ino, fh2), EIO)
	h.ok(h.sync(fuseproto.OpFsync, ino, fh2))
	if a := h.attr(ino); a.Size != 0 {
		t.Fatalf("a commit after the last close claimed size %d", a.Size)
	}
}

// A drain that cuts the node's writes past the size another node truncated to drops the kernel's
// attributes of the file, whose size counted them.
func TestADrainCuttingTheNodesWritesDropsTheKernelsSize(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("before")))
	h.truncatedElsewhere(ino)
	h.replies = nil
	h.m.Drain(&h.ctx, h.ask(ino), &h.out)
	h.serve()
	if !h.invalidated(ino) {
		t.Fatal("the drain left the kernel a size counting the writes it cut")
	}
}

// A drain at another node's truncate below the size the kernel was shown drops the kernel's
// attributes of the file even with every write of the node committed: a short READ would cut the
// kernel's size and drop an older LOOKUP's answer. A reopen reads the new size.
func TestADrainLoweringTheStoredSizeDropsTheKernelsSize(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("before")))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	if _, _, a, err := fuseproto.DecodeAttrOut(h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}))); err != nil || a.Size != 6 {
		t.Fatalf("shown size %d: %v", a.Size, err)
	}
	a := h.attr(ino)
	a.Size = 1
	h.setAttr(ino, a)
	h.replies = nil
	h.m.Drain(&h.ctx, h.ask(ino), &h.out)
	h.serve()
	if !h.invalidated(ino) {
		t.Fatal("the drain left the kernel a size the truncate lowered")
	}
	h.open(ino)
	if _, _, a, err := fuseproto.DecodeAttrOut(h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}))); err != nil || a.Size != 1 {
		t.Fatalf("a reopen reads size %d: %v", a.Size, err)
	}
}

// A drain at a truncate that leaves the size the kernel was shown keeps the kernel's attributes.
func TestADrainLeavingTheShownSizeKeepsTheKernelsAttributes(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("before")))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	a := h.attr(ino)
	a.Mtime++
	h.setAttr(ino, a)
	h.replies = nil
	h.m.Drain(&h.ctx, h.ask(ino), &h.out)
	h.serve()
	if h.invalidated(ino) {
		t.Fatal("a drain that left the size dropped the kernel's attributes")
	}
}

// A drain answers only once the node's chunk writes of the file landed, a WRITE's sent through or
// the flush of its buffered bytes the drain sends: the owner purges once the openers answered, and
// a write landing after the purge would bring back bytes past the cut.
func TestADrainAnswersOnceTheFilesChunkWritesLanded(t *testing.T) {
	for _, c := range []struct {
		name string
		cfg  Config
	}{
		{"through", Config{}},
		{"writing back", Config{Grants: granted(0, 2), WriteBack: 1 << 20}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newMount(t, c.cfg)
			ino, fh := h.create(meta.RootInode, "f")
			h.held = true
			h.write(ino, fh, 0, []byte("in flight"))
			h.m.Drain(&h.ctx, h.ask(ino), &h.out)
			h.serve()
			drained := func() bool {
				return slices.ContainsFunc(h.regs, func(rd Read) bool { return rd.Reg == meta.RegDrained })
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
		})
	}
}

// A drain that waits behind a WRITE's raise of the allocation answers once that WRITE's bytes landed
// too: the owner purges once the openers answered, and the purge would zero an acknowledged write
// that its answer did not count.
func TestADrainBehindAWritesRaiseAnswersOnceItLanded(t *testing.T) {
	for _, c := range []struct {
		name string
		cfg  Config
	}{
		{"through", Config{}},
		{"writing back", Config{Grants: granted(0, 2), WriteBack: 1 << 20}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newMount(t, c.cfg)
			ino, fh := h.create(meta.RootInode, "f")
			h.held = true
			h.write(ino, fh, core.ChunkSize, []byte("after its raise"))
			if len(h.sent) != 1 || len(h.chunks) != 0 {
				t.Fatalf("%d Txns and %d chunk writes in flight, want the raise alone", len(h.sent), len(h.chunks))
			}
			h.m.Drain(&h.ctx, h.ask(ino), &h.out)
			h.serve()
			h.answerTxn(h.sent[0])
			h.serve()
			drained := func() bool {
				return slices.ContainsFunc(h.regs, func(rd Read) bool { return rd.Reg == meta.RegDrained })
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
		})
	}
}

// A drain's attributes are the machine's own change: a GETATTR's fetch read before the drain took
// them, and answered after, is fetched again rather than bring back the size the truncate cut.
func TestAGetattrFetchFromBeforeADrainIsNotTaken(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("before")))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.held = true
	ga := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
	if len(h.reads) != 1 {
		t.Fatalf("%d reads in flight", len(h.reads))
	}
	old, rd := h.scanNow(h.reads[0]), h.reads[0]
	h.reads = nil
	a := h.attr(ino)
	a.Size = 1
	h.setAttr(ino, a)
	h.m.Drain(&h.ctx, h.ask(ino), &h.out)
	h.held = false
	h.serve()
	h.m.ReadDone(&h.ctx, rd.Token, old, &h.out)
	h.serve()
	if _, _, a, err := fuseproto.DecodeAttrOut(h.ok(ga)); err != nil || a.Size != 1 {
		t.Fatalf("a GETATTR after the drain answered size %d: %v", a.Size, err)
	}
}

// A smaller size truncates, its own writes not yet committed past it cut and the purge entry from
// the new size merged into the pending one; a larger one waits until no purge is pending, then
// extends. Its wait overshoots a purge that ends in its first PurgePoll by at most PurgePollMin, and
// a longer one's by at most PurgePoll, which also bounds how often it reads the entry.
func TestSetattrTruncatesAndExtendsOnceThePurgeRan(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	size := func(s uint64) uint64 {
		return h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: s}})
	}
	h.ok(h.write(ino, fh, 0, make([]byte, 100)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.ok(h.write(ino, fh, 100, make([]byte, 50)))
	if _, _, a, err := fuseproto.DecodeAttrOut(h.ok(size(120))); err != nil || a.Size != 120 {
		t.Fatalf("truncate answered %+v %v", a, err)
	}
	h.ok(size(40))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	key, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
	var r meta.ScanResult
	if err := h.s.Scan(key, append(bytes.Clone(key), 0), 1, &r); err != nil || len(r.KVs) != 1 {
		t.Fatalf("no purge entry: %v", err)
	}
	if p, err := meta.DecodePurge(r.KVs[0].Value); err != nil || p != (meta.Purge{Start: 40, End: 1}) {
		t.Fatalf("purge entry %+v %v", p, err)
	}
	if a := h.attr(ino); a.Size != 40 || a.AllocEnd != 1 {
		t.Fatalf("truncate stored %+v", a)
	}
	h.held = true
	u := size(80)
	var waits []core.Tick
	var waited core.Tick
	for i := 0; waited < 3*PurgePoll && i < 100; i++ {
		rs := h.reads
		h.reads = nil
		for _, rd := range rs {
			if rd.Poll {
				want := PurgePollMin
				if waited >= PurgePoll {
					want = PurgePoll
				}
				if waits = append(waits, rd.After); rd.After != want {
					t.Fatalf("after %d of polling the extension looked again %d later, want %d: sooner reads the entry more often, later overshoots the purge's end: waits %v", waited, rd.After, want, waits)
				}
				waited += rd.After
			}
			h.answerRead(rd)
		}
		h.serve()
	}
	if waited < 3*PurgePoll {
		t.Fatalf("the extension stopped polling the pending purge after %v", waits)
	}
	if slices.ContainsFunc(h.replies, func(b []byte) bool { return binary.LittleEndian.Uint64(b[8:]) == u }) {
		t.Fatal("an extension over a pending purge was answered")
	}
	h.apply(&meta.Txn{Ops: []meta.Op{meta.Delete(key)}})
	h.held = false
	for _, rd := range h.reads {
		h.answerRead(rd)
	}
	h.serve()
	h.ok(u)
	if a := h.attr(ino); a.Size != 80 {
		t.Fatalf("extension stored %+v", a)
	}
}

// A truncate to a size past the committed one but below the node's own writes not yet committed
// commits that size over a pending purge's range, so it waits for the purge as an extension does.
func TestATruncateAboveTheCommittedSizeWaitsForThePurge(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, make([]byte, 100)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.ok(h.write(ino, fh, 100, make([]byte, 50)))
	key, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
	h.apply(&meta.Txn{Ops: []meta.Op{meta.Put(key, meta.AppendPurge(nil, meta.Purge{Start: 100, End: 1}))}})
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 120}})
	for polls, i := 0, 0; polls < 2 && i < 10; i++ {
		rs := h.reads
		h.reads = nil
		for _, rd := range rs {
			if rd.Poll {
				polls++
			}
			h.answerRead(rd)
		}
		h.serve()
	}
	if a := h.attr(ino); a.Size != 100 {
		t.Fatalf("the truncate committed %+v over a pending purge", a)
	}
	h.apply(&meta.Txn{Ops: []meta.Op{meta.Delete(key)}})
	h.held = false
	for _, rd := range h.reads {
		h.answerRead(rd)
	}
	h.serve()
	h.ok(u)
	if a := h.attr(ino); a.Size != 120 {
		t.Fatalf("the truncate stored %+v", a)
	}
}

// An extension whose read of the purge entry finds none, answered before another node's
// truncate whose attributes it then reads, waits for that truncate's purge: its Txn checks the
// entry absent.
func TestAnExtensionWaitsForAPurgeItsEntryReadPreceded(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, make([]byte, 100)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	key, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 200}})
	rs := h.reads
	h.reads = nil
	for _, rd := range rs {
		if bytes.Equal(rd.Start, key) {
			h.answerRead(rd)
		}
	}
	a := h.attr(ino)
	b := a
	b.Size = 20
	f := meta.FS{Volume: vol}
	if err := f.Truncate(ino, &a, &b, nil); err != nil {
		t.Fatal(err)
	}
	h.apply(&f.Txn)
	for _, rd := range rs {
		if !bytes.Equal(rd.Start, key) {
			h.answerRead(rd)
		}
	}
	round := func() {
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
	for range 5 {
		round()
	}
	if h.replied(u) {
		t.Fatalf("an extension over a pending purge was answered, the file %+v", h.attr(ino))
	}
	h.apply(&meta.Txn{Ops: []meta.Op{meta.Delete(key)}})
	for i := 0; i < 5 && !h.replied(u); i++ {
		round()
	}
	h.ok(u)
	if a := h.attr(ino); a.Size != 200 {
		t.Fatalf("extension stored %+v", a)
	}
}

// A truncate above the committed size but below the node's own writes, whose read of the purge
// entry finds none, answered before another node's truncate whose attributes it then reads, waits
// for that truncate's purge as an extension does: the other truncate lowered alloc_end, so its own
// purge range is empty and its Txn checked no entry.
func TestATruncateUpBelowTheNodesWritesWaitsForAPurgeItsEntryReadPreceded(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, make([]byte, 100)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.ok(h.write(ino, fh, 2*core.ChunkSize, bytes.Repeat([]byte{1}, 8)))
	key, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: core.ChunkSize + core.ChunkSize/2}})
	rs := h.reads
	h.reads = nil
	for _, rd := range rs {
		if bytes.Equal(rd.Start, key) {
			h.answerRead(rd)
		}
	}
	a := h.attr(ino)
	b := a
	b.Size = 10
	f := meta.FS{Volume: vol}
	if err := f.Truncate(ino, &a, &b, nil); err != nil {
		t.Fatal(err)
	}
	h.apply(&f.Txn)
	for _, rd := range rs {
		if !bytes.Equal(rd.Start, key) {
			h.answerRead(rd)
		}
	}
	for range 5 {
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
	if h.replied(u) {
		t.Fatalf("a truncate up over a pending purge was answered, the file %+v", h.attr(ino))
	}
}

// An extension after the node's own truncate commits once the purge ran, though another node
// changes the file's attributes before each round of its reads is answered, as one writing and
// committing the same file does (truncate-run seed 2241, writing through): taking each change as
// a truncate that may have left a purge, it read the entry, then the attributes again, for ever.
func TestAnExtensionCommitsWhileAnotherNodeKeepsChangingTheFile(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	size := func(s uint64) uint64 {
		return h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: s}})
	}
	h.ok(h.write(ino, fh, 0, make([]byte, 100)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.ok(size(40))
	key, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
	h.apply(&meta.Txn{Ops: []meta.Op{meta.Delete(key)}})
	h.held = true
	u := size(80)
	for i := 0; i < 20 && !h.replied(u); i++ {
		a := h.attr(ino)
		a.Mtime++
		h.setAttr(ino, a)
		rs := h.reads
		h.reads = nil
		for _, rd := range rs {
			h.answerRead(rd)
		}
		h.serve()
		ss := h.sent
		h.sent = nil
		for _, s := range ss {
			h.answerTxn(s)
		}
		h.serve()
	}
	h.ok(u)
	if a := h.attr(ino); a.Size != 80 {
		t.Fatalf("extension stored %+v", a)
	}
}

// changingRounds answers what the node sent, round by round, changing the file's mtime before
// each round's reads are answered, as another node writing and committing the file does, until u
// is answered or n rounds pass.
func changingRounds(h *mount, ino, u uint64, n int) {
	for i := 0; i < n && !h.replied(u); i++ {
		a := h.attr(ino)
		a.Mtime++
		h.setAttr(ino, a)
		rs := h.reads
		h.reads = nil
		for _, rd := range rs {
			h.answerRead(rd)
		}
		h.serve()
		for len(h.sent)+len(h.chunks) > 0 {
			ss, cs := h.sent, h.chunks
			h.sent, h.chunks = nil, nil
			for _, s := range ss {
				h.answerTxn(s)
			}
			for _, c := range cs {
				h.answerChunk(c)
			}
			h.serve()
		}
	}
}

// truncatedAndPurged is a file of the node's whose own truncate to 40 bytes it took and whose
// purge ran, so that its next extension waits to read the purge entry absent.
func truncatedAndPurged(h *mount) (ino, fh uint64) {
	ino, fh = h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, make([]byte, 100)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 40}}))
	key, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
	h.apply(&meta.Txn{Ops: []meta.Op{meta.Delete(key)}})
	return ino, fh
}

// An fsync committing a write past the size commits while another node keeps changing the file:
// it reads the attributes, then the purge entry, then the attributes again, as SETATTR did
// before Extend (truncate-run seed 2241).
func TestAnExtendingWritesFsyncCommitsWhileAnotherNodeKeepsChangingTheFile(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := truncatedAndPurged(h)
	h.ok(h.write(ino, fh, 40, bytes.Repeat([]byte{1}, 40)))
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: fh})
	changingRounds(h, ino, u, 40)
	h.ok(u)
	if a := h.attr(ino); a.Size != 80 {
		t.Fatalf("fsync stored %+v", a)
	}
}

// An fsync committing a write past the size, its attributes read again with the purge entry,
// waits for another node's truncate whose entry that read preceded: its Txn checks the entry absent.
func TestAnExtendingWritesFsyncWaitsForAPurgeItsEntryReadPreceded(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, make([]byte, 100)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.ok(h.write(ino, fh, 100, bytes.Repeat([]byte{1}, 40)))
	key, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
	a := h.attr(ino)
	a.AllocEnd++
	h.setAttr(ino, a)
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: fh})
	for len(h.reads) == 0 {
		ss, cs := h.sent, h.chunks
		h.sent, h.chunks = nil, nil
		for _, s := range ss {
			h.answerTxn(s)
		}
		for _, c := range cs {
			h.answerChunk(c)
		}
		h.serve()
	}
	rs := h.reads
	h.reads = nil
	for _, rd := range rs {
		if bytes.Equal(rd.Start, key) {
			h.answerRead(rd)
		}
	}
	a = h.attr(ino)
	b := a
	b.Size = 10
	f := meta.FS{Volume: vol}
	if err := f.Truncate(ino, &a, &b, nil); err != nil {
		t.Fatal(err)
	}
	h.apply(&f.Txn)
	for _, rd := range rs {
		if !bytes.Equal(rd.Start, key) {
			h.answerRead(rd)
		}
	}
	round := func() {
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
	for range 5 {
		round()
	}
	if h.replied(u) {
		t.Fatalf("an fsync extending the file over a pending purge was answered, the file %+v", h.attr(ino))
	}
	h.apply(&meta.Txn{Ops: []meta.Op{meta.Delete(key)}})
	for i := 0; i < 5 && !h.replied(u); i++ {
		round()
	}
	h.ok(u)
	if a := h.attr(ino); a.Size != 140 {
		t.Fatalf("fsync stored %+v", a)
	}
}

const invPurgeMisses = "a purge never misses a chunk written before a crash"

// scanner reads at most limit keys of [start, end) from a MetaStore state.
type scanner func(start, end []byte, limit int, r *meta.ScanResult) error

// stored is the attributes of ino in a MetaStore state, if it holds them, and ino's purge entry if one is pending.
func stored(scan scanner, ino uint64) (a meta.Attr, e meta.Purge, pending, ok bool, err error) {
	k, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino, Tag: meta.InodeAttr})
	var r meta.ScanResult
	if err = scan(k, append(bytes.Clone(k), 0), 1, &r); err != nil {
		return
	}
	ok = len(r.KVs) == 1 && meta.DecodeAttr(r.KVs[0].Value, &a) == nil
	k, _ = meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
	if err = scan(k, append(bytes.Clone(k), 0), 1, &r); err != nil || len(r.KVs) == 0 {
		return
	}
	e, derr := meta.DecodePurge(r.KVs[0].Value)
	return a, e, derr == nil, ok, nil
}

// purges reports whether entry e has its purge free chunk.
func purges(e *meta.Purge, chunk uint64) bool {
	return e.Start == 0 && e.End > chunk && (chunk < e.HoleLo || chunk >= e.HoleHi)
}

// notePurges notes what the purge entries pending in a state cover, before the purges run and remove them: of a file
// removed, the entry, in freed; of one that is still there, as the kernel's own truncate after a failed direct write
// leaves it, it takes from wrote the chunks the truncate cut, which a later write must raise the allocation over again.
// Not newest, the state is behind another, so a write may have come since its cuts, and it notes none of them.
func notePurges(scan scanner, newest bool, wrote map[uint64]map[uint64]bool, freed map[uint64]meta.Purge) error {
	for ino, chunks := range wrote {
		if _, noted := freed[ino]; noted {
			continue
		}
		a, e, pending, ok, err := stored(scan, ino)
		switch {
		case err != nil:
			return err
		case pending && !ok:
			freed[ino] = e
		case pending && newest:
			maps.DeleteFunc(chunks, func(chunk uint64, _ bool) bool { return purges(&e, chunk) && !a.Holds(chunk, chunk) })
		}
	}
	return nil
}

// purgeMisses checks that every chunk wrote names as holding data of an inode lies in the
// inode's allocation, or, once the inode is removed, within its purge entry, freed's once the purger
// removed it.
func purgeMisses(scan scanner, wrote map[uint64]map[uint64]bool, freed map[uint64]meta.Purge) error {
	for _, ino := range slices.Sorted(maps.Keys(wrote)) {
		a, e, entry, attr, err := stored(scan, ino)
		if err != nil {
			return err
		}
		if f, ok := freed[ino]; ok && !attr {
			e, entry = f, true
		}
		for _, chunk := range slices.Sorted(maps.Keys(wrote[ino])) {
			if attr && a.Holds(chunk, chunk) || entry && purges(&e, chunk) {
				continue
			}
			return fmt.Errorf("chunk %d of inode %#x lies outside its allocation and its purge entry", chunk, ino)
		}
	}
	return nil
}

func TestAWriteBeforeItsRaiseLeavesAChunkThePurgeMisses(t *testing.T) {
	for _, planted := range []bool{false, true} {
		h := newMount(t, Config{})
		h.m.plant.raiseAfterWrite = planted
		ino, fh := h.create(meta.RootInode, "f")
		h.held = true
		h.write(ino, fh, core.ChunkSize, []byte("x"))
		for _, c := range h.chunks {
			h.answerChunk(c)
		}
		h.m, h.out, h.held = New(h.m.cfg), Output{}, false
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")}))
		if err := h.purgeMisses(); (err != nil) != planted {
			t.Fatalf("planted %v: %v", planted, err)
		}
	}
}

// A drain ask that reaches the mount with no purge of the file pending, as one the owner sent
// again before it counted the mount's answer does once the purge ran, cuts no write: the node's
// acknowledged bytes past the stored size are an extension its next commit owes.
func TestALateDrainAskCutsNoWrite(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("before")))
	h.m.Drain(&h.ctx, h.ask(ino), &h.out)
	h.serve()
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: fh}))
	if a := h.attr(ino); a.Size != 6 {
		t.Fatalf("a drain ask with no purge pending cut an acknowledged write: fsync committed size %d, want 6", a.Size)
	}
}

// The control of TestALateDrainAskCutsNoWrite: without the ask, the same fsync commits the write.
func TestAnFsyncCommitsAWriteNoDrainCut(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("before")))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: fh}))
	if a := h.attr(ino); a.Size != 6 {
		t.Fatalf("fsync committed size %d, want 6", a.Size)
	}
}

// A Txn the machine builds once its mount's lease has run out is held, and failed at the take of
// the next session, never sent: the owner fenced the session and ended the drain it never answered,
// so a FLUSH's next size commit, built after the first failed its check on the truncate, would
// claim writes its purge zeroed (the truncate run's seed 670, found as 1800).
func TestASizeCommitBuiltOnceTheLeaseLapsedClaimsNoPurgedWrite(t *testing.T) {
	h := newMount(t, Config{})
	g, out := h.gate(7)
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 128)))
	h.held = true
	h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh})
	h.ctx.Now = g.until
	h.truncatedElsewhere(ino)
	h.purgeEnds(ino)
	for _, s := range h.sent {
		h.answerTxn(s)
	}
	h.sent = nil
	h.serve()
	h.leaseLapses(g)
	h.nextSessionApplies(g, out, 8)
	if size := h.attr(ino).Size; size != 0 {
		t.Fatalf("the size grew to %d over the purge of the truncate to 0", size)
	}
}

// gate is a Mount over h's machine holding session, with the run's disks and table.
func (h *mount) gate(session uint64) (*Mount, *MountOutput) {
	g := NewMount(Config{Volume: vol, Pool: 1, Mount: 1, SlotLimit: 1 << 20}, 1)
	g.m = h.m
	out := &MountOutput{}
	g.SetSession(&h.ctx, session, meta.SessionLease, out)
	tbl := runTable()
	g.SetMembership(&h.ctx, nil, []meta.DiskAddr{{Disk: 1, At: devAt(0)}, {Disk: 2, At: devAt(1)}, {Disk: 3, At: devAt(2)}}, out)
	g.SetTable(&h.ctx, &tbl, nil, out)
	return g, out
}

// truncatedElsewhere commits another node's truncate of ino to 0, leaving its purge pending.
func (h *mount) truncatedElsewhere(ino uint64) {
	old := h.attr(ino)
	a := old
	a.Mtime, a.Ctime = a.Mtime+1, meta.Ctime(&old, 0)
	f := meta.FS{Volume: vol}
	if err := f.Truncate(ino, &old, &a, nil); err != nil {
		h.t.Fatal(err)
	}
	h.apply(&f.Txn)
}

// purgeEnds ends ino's pending purge, as the shard's leader does once the cut bytes are zero.
func (h *mount) purgeEnds(ino uint64) {
	key, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
	h.apply(&meta.Txn{Ops: []meta.Op{meta.Delete(key)}})
}

// leaseLapses moves time to the end of g's lease and answers every Read and Txn until none is
// left, each Txn through g, which holds those it must not send.
func (h *mount) leaseLapses(g *Mount) {
	h.ctx.Now = g.until
	for i := 0; len(h.reads)+len(h.sent) > 0; i++ {
		if i == 10 {
			h.t.Fatalf("after 10 rounds the mount still sends %d Reads and %d Txns", len(h.reads), len(h.sent))
		}
		rs, ss := h.reads, h.sent
		h.reads, h.sent = nil, nil
		for _, rd := range rs {
			h.answerRead(rd)
		}
		for _, s := range ss {
			n := len(g.held)
			if g.txn(&h.ctx, s); len(g.held) == n {
				h.answerTxn(s)
			}
		}
		h.serve()
	}
}

// nextSessionApplies has g take session and applies the Txns that sends.
func (h *mount) nextSessionApplies(g *Mount, out *MountOutput, session uint64) {
	out.Reset()
	g.SetSession(&h.ctx, session, meta.SessionLease, out)
	for _, act := range out.Actions {
		var txn meta.Txn
		if _, kind, _, ok := meta.Peek(&act.Msg); act.Kind == core.ActNetSend && ok && kind == meta.KindTxn {
			if err := meta.DecodeTxn(h.ctx.Pool, &act.Msg, &txn); err != nil {
				h.t.Fatal(err)
			}
			h.apply(&txn)
		}
	}
}

// An fsync whose Txn failed on another node's pending purge waits for it with polled reads of
// the entry, sending no Txn until the entry goes: each read again of the attributes reads the entry too.
func TestAnExtendingWritesFsyncPollsForAPurgeItsTxnFailedOn(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, make([]byte, 100)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.ok(h.write(ino, fh, 100, bytes.Repeat([]byte{1}, 40)))
	key, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
	a := h.attr(ino)
	a.AllocEnd++
	h.setAttr(ino, a)
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: fh})
	for len(h.reads) == 0 {
		ss, cs := h.sent, h.chunks
		h.sent, h.chunks = nil, nil
		for _, s := range ss {
			h.answerTxn(s)
		}
		for _, c := range cs {
			h.answerChunk(c)
		}
		h.serve()
	}
	rs := h.reads
	h.reads = nil
	for _, rd := range rs {
		if bytes.Equal(rd.Start, key) {
			h.answerRead(rd)
		}
	}
	a = h.attr(ino)
	b := a
	b.Size = 10
	f := meta.FS{Volume: vol}
	if err := f.Truncate(ino, &a, &b, nil); err != nil {
		t.Fatal(err)
	}
	h.apply(&f.Txn)
	for _, rd := range rs {
		if !bytes.Equal(rd.Start, key) {
			h.answerRead(rd)
		}
	}
	txns := 0
	for range 10 {
		rs, ss := h.reads, h.sent
		h.reads, h.sent = nil, nil
		txns += len(ss)
		for _, rd := range rs {
			h.answerRead(rd)
		}
		for _, s := range ss {
			h.answerTxn(s)
		}
		h.serve()
	}
	if txns > 2 || h.replied(u) {
		t.Fatalf("the fsync sent %d Txns while the purge it waits for stayed pending, answered %v", txns, h.replied(u))
	}
}

// A write into the allocation's hole raises it, and the raise commits the node's writes past the
// size, so with another node's truncate pending it waits for that purge as an extension does: its
// own writes past the cut, which no drain has cut yet, would otherwise commit a size over the
// purge's range.
func TestAWriteIntoTheHoleWaitsForAPurgeAsAnExtensionDoes(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 2*core.ChunkSize, []byte("x")))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	if a := h.attr(ino); a.HoleLo != 1 || a.HoleHi != 2 {
		t.Fatalf("a write two chunks past a new file's first left the allocation %+v", a)
	}
	h.ok(h.write(ino, fh, 2*core.ChunkSize+1, make([]byte, 100)))
	key, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
	a := h.attr(ino)
	b := a
	b.Size = 2*core.ChunkSize - 10
	f := meta.FS{Volume: vol}
	if err := f.Truncate(ino, &a, &b, nil); err != nil {
		t.Fatal(err)
	}
	h.apply(&f.Txn)
	h.held = true
	u := h.write(ino, fh, core.ChunkSize, []byte("y"))
	round := func() {
		rs, ss := h.reads, h.sent
		h.reads, h.sent = nil, nil
		for _, rd := range rs {
			h.answerRead(rd)
		}
		for _, s := range ss {
			h.answerTxn(s)
		}
		for _, c := range h.chunks {
			h.answerChunk(c)
		}
		h.chunks = nil
		h.serve()
	}
	for range 5 {
		round()
	}
	if a := h.attr(ino); a.Size > b.Size {
		t.Fatalf("with the purge from %d pending the file's size is %d", b.Size, a.Size)
	}
	h.apply(&meta.Txn{Ops: []meta.Op{meta.Delete(key)}})
	for i := 0; i < 5 && !h.replied(u); i++ {
		round()
	}
	h.ok(u)
	if a := h.attr(ino); !a.Holds(1, 1) {
		t.Fatalf("the write into the hole left the allocation %+v", a)
	}
}

// A drain that cuts a node's uncommitted writes leaves it no claim on the file's size: once another
// node truncates the file lower, a truncate back up to the size the drain cut at grows it.
func TestATruncateGrowsAFileCutTwiceByAnotherNode(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	other := otherNode(h)
	other.entry(other.lookup(meta.RootInode, "f"))
	ofh := other.open(ino).Fh
	other.ok(other.write(ino, ofh, 0, words(1, 0, 256)))
	other.ok(other.sync(fuseproto.OpFlush, ino, ofh))
	truncate := func(h *mount, size uint64) {
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: size}}))
	}
	purge := func() {
		for _, m := range []*mount{h, other} {
			m.m.Drain(&m.ctx, m.ask(ino), &m.out)
			m.serve()
		}
		key, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
		h.punch(ino, key)
	}

	h.ok(h.write(ino, fh, 0, words(2, 0, 512)))
	truncate(other, 128)
	purge()
	truncate(other, 64)
	h.held = true
	grow := h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 128}})
	h.settle()
	purge()
	for h.held = false; h.pollOnce(); {
	}
	h.settle()
	h.ok(grow)
	if got := other.getattrSize(ino); got != 128 {
		t.Errorf("the file is %d bytes after a truncate to 128 returned", got)
	}
}
