package fsclient

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// sendTxnOf runs ask on h until it sends its Txn, and returns that.
func sendTxnOf(h *mount, ask func() uint64) (uint64, TxnSend) {
	u := ask()
	for len(h.sent) == 0 {
		rds := h.reads
		h.reads = nil
		for _, rd := range rds {
			h.answerRead(rd)
		}
		h.serve()
	}
	return u, h.takeSent()[0]
}

// A drain's answer read before the node's own setxattr or rename landed, taken after it: another node
// truncated the file, and the node must hold the cut size and allocation once it answered the drain.
func TestADrainTakesTheCutBesideTheNodesOwnXattrOrRename(t *testing.T) {
	const c = core.ChunkSize
	for name, ask := range map[string]func(h *mount, ino uint64) uint64{
		"setxattr": func(h *mount, ino uint64) uint64 {
			return h.setxattr(ino, "user.a", []byte("v"), 0)
		},
		"rename": func(h *mount, ino uint64) uint64 {
			return h.rename(meta.RootInode, "f", meta.RootInode, "g")
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newMount(t, Config{})
			ino, fh := h.create(meta.RootInode, "f")
			h.ok(h.write(ino, fh, c, []byte("old")))
			h.ok(h.sync(fuseproto.OpFlush, ino, fh))
			h.now += 1000
			h.mtime(ino)
			b := otherNode(h)

			// A stat is served before the truncate, and answered after the drain asked.
			h.held = true
			st := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
			stat := h.reads
			h.reads = nil
			statLate := h.scanNow(stat[0])
			b.now = h.now
			b.resize(ino, 10)
			h.m.Drain(&h.ctx, &meta.DrainAsk{Term: 1, ID: 1, Volume: vol, Inode: ino}, &h.out)
			h.serve()
			drain := h.reads
			h.reads = nil
			drainLate := h.scanNow(drain[0])
			h.m.ReadDone(&h.ctx, stat[0].Token, statLate, &h.out)
			h.serve()
			h.ok(st)
			h.now += 1000
			x := ask(h, ino)
			for len(h.sent) == 0 {
				rds := h.reads
				h.reads = nil
				for _, rd := range rds {
					h.answerRead(rd)
				}
				h.serve()
			}
			s := h.takeSent()[0]
			r := h.apply(s.Txn)
			h.m.TxnDone(&h.ctx, s.Token, &r, nil, &h.out)
			h.serve()
			h.ok(x)
			h.m.ReadDone(&h.ctx, drain[0].Token, drainLate, &h.out)
			for _, rd := range drain[1:] {
				h.answerRead(rd)
			}
			h.serve()
			got, want := h.m.node(ino).attr, h.attr(ino)
			if got.Size != want.Size || got.AllocEnd != want.AllocEnd {
				t.Errorf("after the drain the node holds size %d alloc_end %d, stored %d and %d", got.Size, got.AllocEnd, want.Size, want.AllocEnd)
			}
		})
	}
}

// The node's own fsync or truncate and its own setxattr or rename of the file are in flight at once,
// land in that order, and are answered in the other: the node then holds the size the first set.
func TestTheNodesOwnSizeOutlivesItsOwnXattrOrRenameAnsweredFirst(t *testing.T) {
	second := map[string]func(h *mount, ino uint64) uint64{
		"setxattr": func(h *mount, ino uint64) uint64 { return h.setxattr(ino, "user.a", []byte("v"), 0) },
		"rename": func(h *mount, ino uint64) uint64 {
			return h.rename(meta.RootInode, "f", meta.RootInode, "g")
		},
	}
	first := map[string]struct {
		ask  func(h *mount, ino, fh uint64) uint64
		want string
	}{
		"fsync": {func(h *mount, ino, fh uint64) uint64 { return h.sync(fuseproto.OpFsync, ino, fh) }, "oldnew"},
		"truncate": {func(h *mount, ino, fh uint64) uint64 {
			return h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 2}})
		}, "ol"},
	}
	for a, f := range first {
		for b, ask := range second {
			t.Run(a+"/"+b, func(t *testing.T) {
				h, ino, fh := oldFile(t, plants{})
				h.mtime(ino)
				h.now += 1000
				if a == "fsync" {
					h.ok(h.write(ino, fh, 3, []byte("new")))
				}
				h.now += 1000
				h.held = true
				u, s := sendTxnOf(h, func() uint64 { return f.ask(h, ino, fh) })
				r := h.apply(s.Txn)
				if r.FailedCheck != -1 {
					t.Fatalf("%+v", r)
				}
				h.now += 1000
				x, sx := sendTxnOf(h, func() uint64 { return ask(h, ino) })
				h.answerTxn(sx)
				h.serve()
				h.ok(x)
				h.m.TxnDone(&h.ctx, s.Token, &r, nil, &h.out)
				h.serve()
				body := h.ok(u)
				if a == "truncate" {
					if _, _, at, err := fuseproto.DecodeAttrOut(body); err != nil || at.Size != 2 {
						t.Errorf("ftruncate(2) answered size %d (%v)", at.Size, err)
					}
				}
				if s := h.attr(ino).Size; s != uint64(len(f.want)) {
					t.Fatalf("stored size %d", s)
				}
				if got := h.readAll(ino, fh); got != f.want {
					t.Errorf("a read after the %s answered gave %q, want %q", a, got, f.want)
				}
			})
		}
	}
}

// After the drain of TestADrainTakesTheCut..., a write past the cut is acknowledged and fsynced: it is
// drainBesideSetxattr has the drain of TestADrainTakesTheCut... taken, the node write past the cut and
// fsync, and the purge run. It returns what another node then reads there.
func drainBesideSetxattr(t *testing.T, p plants) string {
	const c = core.ChunkSize
	h := newMount(t, Config{})
	h.m.plant = p
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, c, []byte("old")))
	h.ok(h.sync(fuseproto.OpFlush, ino, fh))
	h.now += 1000
	h.mtime(ino)
	b := otherNode(h)
	h.held = true
	st := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
	stat := h.reads
	h.reads = nil
	statLate := h.scanNow(stat[0])
	b.now, b.held = h.now, false
	b.resize(ino, 10)
	h.m.Drain(&h.ctx, &meta.DrainAsk{Term: 1, ID: 1, Volume: vol, Inode: ino}, &h.out)
	h.serve()
	drain := h.reads
	h.reads = nil
	key, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
	drainLate := append(h.scanNow(drain[0]), h.scanNow(Read{Start: key, End: append(bytes.Clone(key), 0), Limit: 1})...)
	h.m.ReadDone(&h.ctx, stat[0].Token, statLate, &h.out)
	h.serve()
	h.ok(st)
	h.now += 1000
	x, sx := sendTxnOf(h, func() uint64 { return h.setxattr(ino, "user.a", []byte("v"), 0) })
	h.answerTxn(sx)
	h.serve()
	h.ok(x)
	h.m.ReadDone(&h.ctx, drain[0].Token, drainLate, &h.out)
	h.serve()
	h.reads = nil
	h.held = true
	w := h.write(ino, fh, c, []byte("new"))
	h.chunksLand()
	h.purgeNow(ino)
	h.held = false
	h.settle()
	h.serve()
	h.ok(w)
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	b.replies = nil
	return string(b.read(ino, b.open(ino).Fh, c, 3))
}

func TestAWriteAfterADrainBesideASetxattrOutlivesThePurge(t *testing.T) {
	if got := drainBesideSetxattr(t, plants{}); got != "new" {
		t.Errorf("another node reads %q of an acknowledged, fsynced write", got)
	}
}

// Planted ctimeAlone, the purge zeroes the write.
func TestACtimeRaisedAloneLosesAWriteToThePurge(t *testing.T) {
	if got := drainBesideSetxattr(t, plants{ctimeAlone: true}); got == "new" {
		t.Error("the planted bug went unseen")
	}
}

// writeAfterACut has another node cut a file, and ask, a call of this node's that reads the attributes
// after the cut, answered before the drain of the cut is. The node then writes at the cut, the purge
// runs, and the node fsyncs. It returns what another node reads there.
func writeAfterACut(t *testing.T, p plants, ask func(h *mount, ino uint64) uint64) string {
	h := newMount(t, Config{})
	h.m.plant = p
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(8192)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.now += 1000
	b := otherNode(h)
	h.peers = []*mount{h, b}
	b.now = h.now
	b.resize(ino, 10)
	h.now += 1000
	if ask != nil {
		h.ok(ask(h, ino))
	}
	h.m.Drain(&h.ctx, &meta.DrainAsk{Term: 1, ID: 1, Volume: vol, Inode: ino}, &h.out)
	h.serve()

	h.held = true
	w := h.write(ino, fh, 10, []byte("new"))
	h.chunksLand()
	h.purgeNow(ino)
	h.held = false
	h.settle()
	h.serve()
	h.chunksLand()
	h.settle()
	h.ok(w)
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	b.replies = nil
	return string(b.read(ino, b.open(ino).Fh, 10, 3))
}

func setXattr(h *mount, ino uint64) uint64 { return h.setxattr(ino, "user.a", []byte("v"), 0) }

func TestAWriteAfterACutTheNodesOwnCallBroughtOutlivesThePurge(t *testing.T) {
	for _, c := range []struct {
		name string
		ask  func(h *mount, ino uint64) uint64
	}{
		{"none", nil},
		{"stat", func(h *mount, ino uint64) uint64 {
			return h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
		}},
		{"setxattr", setXattr},
		{"rename", func(h *mount, ino uint64) uint64 { return h.rename(meta.RootInode, "f", meta.RootInode, "g") }},
		{"chmod", func(h *mount, ino uint64) uint64 {
			return h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o600}})
		}},
		{"link", func(h *mount, ino uint64) uint64 {
			return h.send(fuseproto.Request{Opcode: fuseproto.OpLink, NodeID: meta.RootInode, OldNodeID: ino, Name: []byte("g")})
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := writeAfterACut(t, plants{}, c.ask); got != "new" {
				t.Errorf("another node reads %q of an acknowledged, fsynced write", got)
			}
		})
	}
}

// Planted cutUnmarked, the purge zeroes the write.
func TestACutBroughtUnmarkedLosesTheNextWriteToThePurge(t *testing.T) {
	if got := writeAfterACut(t, plants{cutUnmarked: true}, setXattr); got == "new" {
		t.Error("the planted bug went unseen")
	}
}

// The node settles a file before it writes past a dead client's bytes. Another node truncates the
// file, and a stat shows that, before the settle is answered: the node goes on holding the cut size.
func TestALateSettlesAnswerReplacesNoNewerAttributes(t *testing.T) {
	h, ino, fh := gapMount(t)
	h.deadWrite(ino, 8192)
	h.held = true
	h.write(ino, fh, 12288, pattern(4096))
	for len(h.sent) == 0 && h.step() {
	}
	settle := h.takeSent()[0]
	r := h.apply(settle.Txn)
	h.held = false
	h.now += 1000
	b := otherNode(h)
	b.resize(ino, 10)
	if s := h.sizeAnswered(ino); s != 10 {
		t.Fatalf("a stat gives size %d of a file cut to 10", s)
	}
	h.held = true
	h.m.TxnDone(&h.ctx, settle.Token, &r, nil, &h.out)
	h.serve()
	if got, want := h.m.node(ino).attr, h.attr(ino); got != want {
		t.Errorf("the node holds %+v once its settle is answered, stored %+v", got, want)
	}
}

// As above, but the other node's fsync inside the size moves the mtime alone, and lands before the
// settle, whose Txn compares none.
func TestASettlesAnswerKeepsTheMtimeAStatBrought(t *testing.T) {
	h, ino, fh := gapMount(t)
	h.deadWrite(ino, 8192)
	h.held = true
	h.write(ino, fh, 12288, pattern(4096))
	for len(h.sent) == 0 && h.step() {
	}
	settle := h.takeSent()[0]
	h.held = false
	h.now += 1000
	b := otherNode(h)
	bfh := b.open(ino).Fh
	b.ok(b.write(ino, bfh, 0, []byte("new")))
	b.ok(b.sync(fuseproto.OpFsync, ino, bfh))
	h.mtime(ino)
	r := h.apply(settle.Txn)
	h.held = true
	h.m.TxnDone(&h.ctx, settle.Token, &r, nil, &h.out)
	h.serve()
	if got, want := h.m.node(ino).attr, h.attr(ino); r.FailedCheck != -1 || got != want {
		t.Errorf("the node holds %+v once its settle is answered (check %d), stored %+v", got, r.FailedCheck, want)
	}
}

// A file's own truncate leaves the node with the allocation it stored.
func TestATruncatesAnswerHoldsTheAllocationItCut(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, core.ChunkSize, []byte("old")))
	h.ok(h.sync(fuseproto.OpFlush, ino, fh))
	h.resize(ino, 10)
	if got, want := h.m.node(ino).attr, h.attr(ino); got != want {
		t.Errorf("the node holds %+v, stored %+v", got, want)
	}
}

// Of two states of a file, one from before a raise inside its hole, the later is told.
func TestNewerTellsARaiseInsideTheHole(t *testing.T) {
	old := meta.Attr{Mode: meta.ModeFile | 0o644, Nlink: 1, Size: 10 * core.ChunkSize, AllocEnd: 10, HoleLo: 2, HoleHi: 9, Mtime: 5, Ctime: 5}
	raised := old
	raised.Raise(2, 2, 1)
	if raised == old {
		t.Fatal("no raise")
	}
	if !newer(&raised, &old) {
		t.Errorf("%+v is not told from the older %+v", raised, old)
	}
}

// Another node's fsync lands while the node's raise of the allocation is in flight, and a stat shows it
// before the raise is answered: the node holds the allocation it raised.
func TestARaiseAnsweredAfterAnotherNodesFsyncIsHeld(t *testing.T) {
	h, ino, fh := oldFile(t, plants{})
	b := otherNode(h)
	bfh := b.open(ino).Fh
	h.mtime(ino)
	h.held = true
	w, s := sendTxnOf(h, func() uint64 { return h.write(ino, fh, core.ChunkSize, []byte("x")) })
	st := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
	stat := h.reads
	h.reads = nil
	h.now += 5000
	b.now, b.held, b.reads, b.sent = h.now, false, nil, nil
	b.ok(b.write(ino, bfh, 0, []byte("OLD")))
	b.ok(b.sync(fuseproto.OpFsync, ino, bfh))
	for _, rd := range stat {
		h.answerRead(rd)
	}
	h.serve()
	h.ok(st)
	h.answerTxn(s)
	h.serve()
	if got, want := h.m.node(ino).attr.AllocEnd, h.attr(ino).AllocEnd; got != want {
		t.Errorf("the node holds alloc_end %d after its raise was answered, stored %d", got, want)
	}
	h.chunksLand()
	h.finish()
	h.ok(w)
}

// A raise's answer brings no mtime, so what the node then holds may have a lower one than a read served
// before the raise, after another node's commit: the raise is still the later.
func TestNewerTellsARaiseOverAnotherNodesCommit(t *testing.T) {
	read := meta.Attr{Mode: meta.ModeFile | 0o644, Nlink: 1, Size: 3, AllocEnd: 1, Mtime: 100, Ctime: 200}
	held := read
	held.AllocEnd, held.Mtime = 2, 50
	if newer(&read, &held) || !newer(&held, &read) {
		t.Errorf("%+v, read before the raise, passes for later than %+v", read, held)
	}
}

// Each of the four fields newer compares orders two states alone, the ones before it alike.
func TestNewerTellsEachFieldAChangeMoves(t *testing.T) {
	held := meta.Attr{Mode: meta.ModeFile | 0o644, Nlink: 1, Size: 3, AllocEnd: 1, Mtime: 5, Ctime: 5}
	for name, later := range map[string]func(a *meta.Attr){
		"ctime":     func(a *meta.Attr) { a.Ctime, a.Mtime, a.Size, a.AllocEnd = 6, 1, 0, 0 },
		"size":      func(a *meta.Attr) { a.Size, a.AllocEnd, a.Mtime = 4, 0, 1 },
		"alloc_end": func(a *meta.Attr) { a.AllocEnd, a.Mtime = 2, 1 },
		"mtime":     func(a *meta.Attr) { a.Mtime = 6 },
	} {
		a := held
		later(&a)
		if !newer(&a, &held) || newer(&held, &a) {
			t.Errorf("%s: %+v is not told later than %+v", name, a, held)
		}
	}
}

// The answer of the node's own fsync, taken after another node cut the file shorter, ends its claim
// on the size it committed.
func TestAnFsyncAnsweredAfterAnotherNodesCutKeepsNoClaim(t *testing.T) {
	h, ino, fh := oldFile(t, plants{})
	h.ok(h.write(ino, fh, 3, []byte("new")))
	h.held = true
	u, s := sendTxnOf(h, func() uint64 { return h.sync(fuseproto.OpFsync, ino, fh) })
	r := h.apply(s.Txn)
	h.held = false
	otherNode(h).resize(ino, 2)
	h.sizeAnswered(ino)
	h.m.TxnDone(&h.ctx, s.Token, &r, nil, &h.out)
	h.serve()
	h.ok(u)
	if s := h.sizeAnswered(ino); s != 2 {
		t.Errorf("a stat gives size %d, stored %d", s, h.attr(ino).Size)
	}
}

// A drain's answer read after another node's cut is taken, though a stat answered from before it was
// taken while it was on its way.
func TestADrainsNewerAnswerIsTakenAfterAnOlderStat(t *testing.T) {
	h, ino, _ := oldFile(t, plants{})
	h.mtime(ino)
	h.held = true
	h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
	stat := h.reads
	h.reads = nil
	old := h.scanNow(stat[0])
	b := otherNode(h)
	b.held = false
	b.resize(ino, 1)
	h.m.Drain(&h.ctx, &meta.DrainAsk{Term: 1, ID: 1, Volume: vol, Inode: ino}, &h.out)
	h.serve()
	drain := h.reads
	h.reads = nil
	h.m.ReadDone(&h.ctx, stat[0].Token, old, &h.out)
	h.serve()
	for _, rd := range drain {
		h.answerRead(rd)
	}
	h.serve()
	if s := h.m.node(ino).attr.Size; s != 1 {
		t.Errorf("the node holds size %d after the drain, stored %d", s, h.attr(ino).Size)
	}
}

// Planted ctimeAlone, a read ends short of the fsynced bytes.
func TestACtimeRaisedAloneHidesTheNodesFsync(t *testing.T) {
	h, ino, fh := oldFile(t, plants{ctimeAlone: true})
	h.ok(h.write(ino, fh, 3, []byte("new")))
	h.held = true
	u, s := sendTxnOf(h, func() uint64 { return h.sync(fuseproto.OpFsync, ino, fh) })
	r := h.apply(s.Txn)
	h.now += 1000
	x, sx := sendTxnOf(h, func() uint64 { return h.rename(meta.RootInode, "f", meta.RootInode, "g") })
	h.answerTxn(sx)
	h.serve()
	h.ok(x)
	h.m.TxnDone(&h.ctx, s.Token, &r, nil, &h.out)
	h.serve()
	h.ok(u)
	if got := h.readAll(ino, fh); got == "oldnew" {
		t.Error("the planted bug went unseen")
	}
}

// Another node cuts the file while this node's kernel holds its old size under an attribute timeout,
// and a call of this node's reads the attributes before the cut's drain does: the drain still has the
// kernel drop that size.
func TestADrainDropsTheKernelsSizeAfterTheNodesOwnCallBroughtTheCut(t *testing.T) {
	for _, c := range []struct {
		name string
		ask  func(h *mount, ino uint64) uint64
	}{
		{"none", nil},
		{"setxattr", func(h *mount, ino uint64) uint64 { return h.setxattr(ino, "user.a", []byte("v"), 0) }},
		{"getxattr", func(h *mount, ino uint64) uint64 { h.ctx.Now += 2_000_000; return h.getxattr(ino, "user.b", 100) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newMount(t, Config{})
			ino, fh := h.create(meta.RootInode, "f")
			h.ok(h.write(ino, fh, 0, pattern(8192)))
			h.ok(h.sync(fuseproto.OpFsync, ino, fh))
			h.now += 1000
			b := otherNode(h)
			b.now = h.now
			_, _, a, err := fuseproto.DecodeAttrOut(h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})))
			if err != nil || a.Size != 8192 {
				t.Fatalf("shown %d: %v", a.Size, err)
			}
			b.resize(ino, 10)
			h.now += 1000
			if c.ask != nil {
				c.ask(h, ino)
				h.serve()
			}
			h.replies = nil
			h.m.Drain(&h.ctx, &meta.DrainAsk{Term: 1, ID: 1, Volume: vol, Inode: ino}, &h.out)
			h.serve()
			if !h.invalidated(ino) {
				t.Errorf("the drain left the kernel size %d, the node holds %d", a.Size, h.m.node(ino).attr.Size)
			}
		})
	}
}
