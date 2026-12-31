package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// passes moves both clocks of h on by d seconds and runs what its mount's timer would.
func (h *mount) passes(d int64) {
	h.now += d * 1e9
	h.ctx.Now += core.Tick(d * 1e6)
	if at := h.m.SyncDue(); at != 0 && at <= h.ctx.Now {
		h.m.SyncUnsynced(&h.ctx, &h.out)
		h.serve()
	}
}

// looked is the mtime a LOOKUP of f, as of a stat by path, shows.
func (h *mount) looked(name string) int64 {
	e := h.entry(h.send(fuseproto.Request{Opcode: fuseproto.OpLookup, NodeID: meta.RootInode, Name: []byte(name)}))
	return int64(e.Attr.Mtime)*1e9 + int64(e.Attr.MtimeNsec)
}

// The writing node's stat, by path or descriptor, shows a write that returned a second or more after the
// time it showed before, with the file still open and nothing synced (issue #660).
func TestAStatShowsAWriteOfAFileKeptOpen(t *testing.T) {
	for _, wb := range []int{0, 1 << 20} {
		cfg := Config{WriteBack: wb}
		if wb > 0 {
			cfg.Grants = granted(0, 1024)
		}
		h := newMount(t, cfg)
		ino, fh := h.create(meta.RootInode, "log")
		h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
		for i, stat := range []func() int64{func() int64 { return h.mtime(ino) }, func() int64 { return h.looked("log") }} {
			h.now += 7 * 24 * 3600 * 1e9
			before := h.now
			h.ok(h.write(ino, fh, 64, words(2, 0, 64)))
			got := stat()
			if got < before {
				t.Fatalf("write-back %d, stat %d: shown %d after a write at %d", wb, i, got, before)
			}
			if again := stat(); again != got {
				t.Fatalf("write-back %d, stat %d: shown %d, then %d with no write between", wb, i, got, again)
			}
			h.ok(h.sync(fuseproto.OpFsync, ino, fh))
			if a := h.attr(ino); a.Mtime < got {
				t.Fatalf("write-back %d, stat %d: the fsync stored %d, before the %d shown", wb, i, a.Mtime, got)
			}
		}
	}
}

// Writes less than a second apart, and a read's own look at the attributes, move no shown mtime: each move costs the
// file the kernel's pages.
func TestAWriteMovesTheShownMtimeOnceASecondAndForNoRead(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.now += 5e9
	h.ok(h.write(ino, fh, 0, words(2, 0, 64)))
	stored := h.attr(ino).Mtime
	_, _, a, err := fuseproto.DecodeAttrOut(h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino, Fh: fh, OpFlags: fuseproto.GetattrFh})))
	if err != nil {
		t.Fatal(err)
	}
	if got := int64(a.Mtime)*1e9 + int64(a.MtimeNsec); got != stored {
		t.Fatalf("a read was shown %d, not the stored %d", got, stored)
	}
	was, moved := h.mtime(ino), 0
	for range 100 {
		h.now += 50e6
		h.ok(h.write(ino, fh, 0, words(3, 0, 64)))
		if now := h.mtime(ino); now != was {
			was, moved = now, moved+1
		}
	}
	if moved < 4 || moved > 5 {
		t.Fatalf("5 s of writes moved the shown mtime %d times", moved)
	}
}

// Another node's stat shows a file kept open for writing as written to, and its bytes are there to read, half a
// minute after the write, with no fsync, close or unlock; a file nobody writes costs its owner nothing.
func TestAnotherNodeSeesAFileKeptOpenAsWritten(t *testing.T) {
	for _, wb := range []int{0, 1 << 20} {
		cfg := Config{WriteBack: wb}
		if wb > 0 {
			cfg.Grants = granted(0, 1024)
		}
		h := newMount(t, cfg)
		ino, fh := h.create(meta.RootInode, "log")
		h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		b := otherNode(h)
		b.lookup(meta.RootInode, "log")
		for i := range 3 {
			h.passes(24 * 3600)
			before := h.now
			h.ok(h.write(ino, fh, uint64(64*(i+1)), words(uint64(i+2), 0, 64)))
			h.passes(31)
			if got := b.mtime(ino); got < before {
				t.Fatalf("write-back %d: another node is shown %d after a write at %d", wb, got, before)
			}
			if got := b.attr(ino).Size; got != uint64(64*(i+2)) {
				t.Fatalf("write-back %d: another node is shown %d bytes", wb, got)
			}
		}
		n := len(h.txns)
		h.passes(3600)
		h.passes(3600)
		if len(h.txns) != n || h.m.SyncDue() != 0 {
			t.Fatalf("write-back %d: an idle file sent %d Txns, next due at %d", wb, len(h.txns)-n, h.m.SyncDue())
		}
	}
}

// Writes inside a file's size are committed unasked too, but after minutes, as each commit costs the node its cached
// pages of the file.
func TestAnUnaskedCommitOfWritesInPlaceWaitsMinutes(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "table")
	h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	stored := h.attr(ino).Mtime
	h.now += 3600e9
	first := h.now
	for s := 0; s < 330; s += 10 {
		h.ok(h.write(ino, fh, 0, words(uint64(s+2), 0, 64)))
		h.passes(10)
		if a := h.attr(ino); s < 280 && a.Mtime != stored {
			t.Fatalf("committed %d s after the first write", s+10)
		}
	}
	if a := h.attr(ino); a.Mtime < first {
		t.Fatalf("after 330 s the stored mtime is %d, before the first write at %d", a.Mtime, first)
	}
}

// A commit made unasked stores no time for writes a disk refused, whether its own flush or a read's lost them: another
// node keeps the mtime of the last kept write until one is kept again, and the writer hears of the loss at its fsync.
func TestAnUnaskedCommitStoresNoTimeOfALostWrite(t *testing.T) {
	for _, reads := range []bool{false, true} {
		h := newMount(t, Config{WriteBack: 1 << 20, Grants: granted(0, 1024)})
		ino, fh := h.create(meta.RootInode, "log")
		h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		kept := h.attr(ino)
		h.now += 60e9
		h.ok(h.write(ino, fh, 64, words(2, 0, 64)))
		h.noRoom = func(ChunkCall) bool { return true }
		if reads {
			h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Size: 64})
		}
		h.passes(31)
		h.noRoom = nil
		h.passes(31)
		if a := h.attr(ino); a.Mtime != kept.Mtime || a.Size != kept.Size {
			t.Fatalf("read %v: stored mtime %d and size %d after a lost write, from %d and %d", reads, a.Mtime, a.Size, kept.Mtime, kept.Size)
		}
		before := h.now
		h.ok(h.write(ino, fh, 64, words(3, 0, 64)))
		h.passes(31)
		if a := h.attr(ino); a.Mtime < before {
			t.Fatalf("read %v: stored mtime %d after a write kept at %d", reads, a.Mtime, before)
		}
		h.errno(h.sync(fuseproto.OpFsync, ino, fh), ENOSPC)
	}
}

// An unasked commit the metadata refuses for now loses nothing: the writes stay the file's, no handle is told of
// a loss, and the next try stores their size and time.
func TestAnUnaskedCommitThatFailsIsTriedAgain(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "log")
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.now += 60e9
	before := h.now
	h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
	h.held = true
	h.passes(31)
	if len(h.reads)+len(h.sent) == 0 {
		t.Fatal("no commit went out")
	}
	for len(h.reads) > 0 {
		rd := h.reads[0]
		h.reads = h.reads[1:]
		h.answerRead(rd)
		h.serve()
	}
	for _, s := range h.sent {
		h.m.TxnDone(&h.ctx, s.Token, nil, meta.ErrHalted, &h.out)
	}
	h.held, h.sent = false, nil
	h.serve()
	if a := h.attr(ino); a.Mtime >= before {
		t.Fatalf("the refused commit stored %d", a.Mtime)
	}
	h.passes(31)
	if a := h.attr(ino); a.Mtime < before || a.Size != 64 {
		t.Fatalf("the next try stored mtime %d and size %d for 64 bytes written at %d", a.Mtime, a.Size, before)
	}
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
}

// A mount that left the session its file was written under commits nothing of it unasked.
func TestAnUnaskedCommitEndsWithItsSession(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "log")
	h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
	was := h.attr(ino)
	h.m.SetSession(9, &h.out)
	h.serve()
	h.passes(31)
	if a := h.attr(ino); a != was {
		t.Fatalf("a fenced mount stored %+v over %+v", a, was)
	}
}

// A successor commits what its predecessor's file still owed, at the clock's time, once a request gave it that.
func TestASuccessorCommitsItsPredecessorsWritesUnasked(t *testing.T) {
	h, k, w, _ := markedFile(t, 1)
	ino := h.m.handles[w.Fh()].ino
	w.Fsync()
	h.kernel(k, -1)
	h.now += 3600e9
	before := h.now
	w.Write(0, words(5, 0, 8))
	h.kernel(k, -1)
	h.successor(h.m.Handles(nil), h.m.Locks(nil))
	h.passes(31)
	h.lookup(meta.RootInode, "f")
	for range syncRounds {
		h.passes(31)
	}
	if a := h.attr(ino); a.Mtime < before {
		t.Fatalf("the successor stored %d for a write at %d", a.Mtime, before)
	}
}

// A successor whose read's flush lost the buffer it was left commits neither the size nor the time of the lost write
// unasked, and the writer hears of the loss at its fsync.
func TestASuccessorStoresNoTimeOfAKeptWriteItsReadLost(t *testing.T) {
	h := newMount(t, keptConfig(t))
	ino, fh := h.create(meta.RootInode, "log")
	h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	kept := h.attr(ino)
	h.now += 60e9
	h.ok(h.write(ino, fh, 64, words(2, 0, 64)))
	h.keptSuccessor(true)
	h.lookup(meta.RootInode, "log")
	h.noRoom = func(ChunkCall) bool { return true }
	h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Size: 64})
	h.noRoom = nil
	h.passes(31)
	h.passes(31)
	if a := h.attr(ino); a.Mtime != kept.Mtime || a.Size != kept.Size {
		t.Fatalf("stored mtime %d and size %d after a lost write, from %d and %d", a.Mtime, a.Size, kept.Mtime, kept.Size)
	}
	h.errno(h.sync(fuseproto.OpFsync, ino, fh), ENOSPC)
}

// A successor looks at each file its predecessor wrote through that file's own handle: a search of every open file
// for each took 0.3 s in one call at 10,000 files and grew with their square.
func TestASuccessorKnowsTheHandleOfEachUnsyncedFile(t *testing.T) {
	h := newMount(t, Config{})
	var hs []Handle
	for i := range uint64(8) {
		hs = append(hs, Handle{Fh: i + 1, Ino: i + 100, Wrote: i%2 == 0})
	}
	h.m.adopt(hs, &h.out)
	if len(h.m.unsyncedFiles) != 4 {
		t.Fatalf("%d files listed, want the 4 written", len(h.m.unsyncedFiles))
	}
	for _, f := range h.m.unsyncedFiles {
		if f.fh != f.ino-99 {
			t.Errorf("inode %d is listed with handle %d", f.ino, f.fh)
		}
	}
}

// A time a call sets is what a stat shows, though the file was written just before, as rsync -t and cp -p rely on; one
// another node sets back does not hide a later write of this node's.
func TestAStatShowsATimeSetAfterAWrite(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	set := func(m *mount, sec uint64) {
		m.ok(m.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMtime, Mtime: sec}}))
	}
	h.now += 3600e9
	h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
	h.mtime(ino)
	set(h, 5)
	if got := h.mtime(ino); got != 5e9 {
		t.Fatalf("shown %d after the mtime was set to 5 s", got)
	}
	h.now += 3600e9
	h.ok(h.write(ino, fh, 0, words(2, 0, 64)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.mtime(ino)
	b := otherNode(h)
	b.lookup(meta.RootInode, "f")
	set(b, 6)
	if got := h.mtime(ino); got != 6e9 {
		t.Fatalf("shown %d after another node set the mtime to 6 s", got)
	}
	h.now += 3600e9
	before := h.now
	h.ok(h.write(ino, fh, 0, words(3, 0, 64)))
	if got := h.mtime(ino); got < before {
		t.Fatalf("shown %d after a write at %d", got, before)
	}
}

// A file whose first writer's handle is gone is committed through another that wrote it, not another file's.
func TestAnUnaskedCommitOutlivesTheWritersHandle(t *testing.T) {
	h := newMount(t, Config{})
	h.create(meta.RootInode, "another")
	ino, fh := h.create(meta.RootInode, "log")
	fh2 := h.openAs(ino, rdwr).Fh
	h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh})) // As one opened read-only, which commits no one's writes.
	h.passes(5)
	h.ok(h.write(ino, fh2, 64, words(2, 0, 64)))
	h.passes(31)
	if a := h.attr(ino); a.Size != 128 {
		t.Fatalf("stored size %d, want 128", a.Size)
	}
}

// A successor left an extended file and sent no request yet knows no time for the write, so it waits for one.
func TestASuccessorWaitsForTheClockToCommitAnExtension(t *testing.T) {
	h := newMount(t, keptConfig(t))
	ino, fh := h.create(meta.RootInode, "log")
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.now += 3600e9
	before := h.now
	h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
	h.keptSuccessor(true)
	h.passes(31)
	h.lookup(meta.RootInode, "log")
	h.passes(31)
	if a := h.attr(ino); a.Mtime < before || a.Size != 64 {
		t.Fatalf("stored mtime %d and size %d for 64 bytes written at %d", a.Mtime, a.Size, before)
	}
}

// A successor stores nothing unasked for writes its predecessor lost.
func TestASuccessorCommitsNoLostWriteUnasked(t *testing.T) {
	h := newMount(t, Config{WriteBack: 1 << 20, Grants: granted(0, 1024)})
	ino, fh := h.create(meta.RootInode, "log")
	h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	was := h.attr(ino)
	h.now += 60e9
	h.ok(h.write(ino, fh, 64, words(2, 0, 64)))
	h.crash()
	h.lookup(meta.RootInode, "log")
	for range syncRounds + 1 {
		h.passes(31)
	}
	if a := h.attr(ino); a != was {
		t.Fatalf("stored %+v over %+v", a, was)
	}
}

// No more than syncsAtOnce commits are under way unasked, and each file's turn comes.
func TestUnaskedCommitsOfManyFilesAreBounded(t *testing.T) {
	h := newMount(t, Config{})
	const files = 3*syncsAtOnce + 5
	var inos []uint64
	for i := range files {
		ino, fh := h.create(meta.RootInode, string(rune('a'+i%26))+string(rune('a'+i/26)))
		h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
		inos = append(inos, ino)
	}
	h.passes(31)
	if len(h.m.unsyncedFiles) == 0 {
		t.Fatal("every file was committed in one call")
	}
	for range 3 {
		h.passes(0)
	}
	for _, ino := range inos {
		if a := h.attr(ino); a.Size != 64 {
			t.Fatalf("inode %d has size %d", ino, a.Size)
		}
	}
	if h.m.syncing != 0 {
		t.Fatalf("%d commits counted under way", h.m.syncing)
	}
}

// A Mount arms its timer for the first written file's commit, and none while nothing is owed or its lease lapsed.
func TestAMountArmsATimerForUnsyncedWrites(t *testing.T) {
	ctx := &core.Context{Now: 1, Pool: sim.NewPool(64<<20, 1<<16)}
	g := NewMount(Config{Volume: vol, Mount: 1, SlotLimit: 1 << 20}, 1)
	out := &MountOutput{}
	g.SetSession(ctx, 7, meta.SessionLease, out)
	mapMount(ctx, g, out)
	armed := func() (at core.Tick) {
		for _, a := range out.Actions {
			if a.Kind == core.ActSetTimer && a.Timer == SyncTimer {
				at = a.At
			}
		}
		out.Reset()
		return at
	}
	g.out = out
	g.feed(ctx, func(*Output) {})
	if at := armed(); at != 0 {
		t.Fatalf("armed at %d with nothing written", at)
	}
	g.feed(ctx, func(*Output) { g.m.tick = ctx.Now; g.m.wroteUnsynced(g.m.node(5), 5, 1) })
	if at := armed(); at != 1+syncAfter {
		t.Fatalf("armed at %d", at)
	}
	ctx.Now = g.until + 1 + syncAfter
	g.OnEvent(ctx, &core.Event{Kind: core.EvTimer, Timer: SyncTimer}, out)
	if at := armed(); at <= ctx.Now || len(g.m.unsyncedFiles) != 1 {
		t.Fatalf("in a lapse armed at %d, %d files listed", at, len(g.m.unsyncedFiles))
	}
	g.until, g.mapped = ctx.Now+1, false
	g.OnEvent(ctx, &core.Event{Kind: core.EvTimer, Timer: SyncTimer}, out)
	if len(g.m.unsyncedFiles) != 1 {
		t.Fatal("the timer committed with no map of the shards")
	}
	g.mapped = true
	g.OnEvent(ctx, &core.Event{Kind: core.EvTimer, Timer: SyncTimer}, out)
	if len(g.m.unsyncedFiles) != 0 {
		t.Fatal("the timer committed nothing after the lapse")
	}
	g.m = nil // Its session ended with the timer armed.
	g.OnEvent(ctx, &core.Event{Kind: core.EvTimer, Timer: SyncTimer}, out)
}
