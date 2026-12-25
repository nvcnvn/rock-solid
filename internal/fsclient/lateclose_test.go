package fsclient

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// flushed creates f, writes 64 bytes and sends its FLUSH, as a close does while a mapping or a ring
// keeps the file open.
func flushed(h *mount) (ino, fh uint64) {
	h.t.Helper()
	ino, fh = h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
	h.ok(h.sync(fuseproto.OpFlush, ino, fh))
	h.regs = nil
	return ino, fh
}

// settleReads answers every Read h holds but polls.
func (h *mount) settleReads() {
	for {
		i := slices.IndexFunc(h.reads, func(rd Read) bool { return !rd.Poll })
		if i < 0 {
			return
		}
		rd := h.reads[i]
		h.reads = slices.Delete(h.reads, i, i+1)
		h.answerRead(rd)
		h.serve()
	}
}

// wantLost checks that the machine counted the loss of the files inos, and no other, since the last
// call.
func (h *mount) wantLost(inos ...uint64) {
	h.t.Helper()
	var got []uint64
	for _, l := range h.m.losses {
		got = append(got, l.Ino)
	}
	h.m.losses = nil
	if !slices.Equal(got, inos) {
		h.t.Fatalf("counted the losses of %#x, want %#x", got, inos)
	}
}

// What a mapping's pages or a ring write after a file's last FLUSH is committed at its last
// RELEASE, before the open's deregistration: another node reads it and sees an mtime past the
// one its pages are of, whether or not it extends the file or was still buffered.
func TestTheLastReleaseCommitsWhatNoFlushDid(t *testing.T) {
	for _, back := range []bool{false, true} {
		for _, off := range []uint64{0, 64} {
			h := newMount(t, Config{})
			if back {
				h.m.cfg.Grants, h.m.cfg.WriteBack = granted(0, 16), 1<<20
			}
			ino, fh := flushed(h)
			other := otherNode(h)
			pages := other.mtime(ino)
			h.ok(h.write(ino, fh, off, words(2, int64(off), 64)))
			h.ok(h.sync(fuseproto.OpRelease, ino, fh))
			h.wantRegs(meta.RegRelease)
			ofh := other.open(ino).Fh
			if got := other.read(ino, ofh, off, 64); !bytes.Equal(got, words(2, int64(off), 64)) {
				t.Errorf("write back %v: another node reads %d bytes at %d, not the write's", back, len(got), off)
			}
			if other.mtime(ino) == pages {
				t.Errorf("write back %v: the mtime another node keeps pages by did not move at the close of a write at %d", back, off)
			}
		}
	}
}

// A file's last close leaves nothing of it uncommitted: what its FLUSH came before, as a page a
// mapping writes back at munmap, is there for a node that cached the file and opens it after.
func TestAnOpenAfterTheLastCloseSeesWhatWasWrittenAfterItsFlush(t *testing.T) {
	h, k, w, r := markedFile(t, 2)
	ino := h.m.handles[r.Fh()].ino
	r.Read(0, 8)
	h.kernel(k, -1)
	w.Close()
	r.Close()
	h.kernel(k, -1)

	other := otherNode(h)
	fh := other.open(ino).Fh
	other.ok(other.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	other.ok(other.write(ino, fh, 0, words(9, 0, 8)))
	other.ok(other.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
	h.ctx.Now += 10_000_000

	p := k.Process(9)
	p.Open("f", 0)
	h.kernel(k, -1)
	p.Read(0, 8)
	h.kernel(k, -1)
	if want := words(9, 0, 8); !bytes.Equal(p.Data, want) {
		t.Fatalf("the read returned %x, not %x", p.Data, want)
	}
}

// A RELEASE of a handle that could write commits what its process wrote though a reader on the node
// keeps the file open; a reader's RELEASE leaves another's writes to their own close.
func TestAWritersReleaseCommitsBesideAnOpenReader(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := flushed(h)
	h.open(ino)
	r := h.open(ino).Fh
	other := otherNode(h)
	pages := other.mtime(ino)
	h.ok(h.write(ino, fh, 0, words(2, 0, 64)))
	h.ok(h.sync(fuseproto.OpRelease, ino, r))
	if other.mtime(ino) != pages {
		t.Fatal("a reader's close committed another handle's write")
	}
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh, Flags: 2}))
	if other.mtime(ino) == pages {
		t.Fatal("the mtime did not move at the writer's close beside an open reader")
	}
	h.wantRegs(meta.RegOpen, meta.RegOpen)
}

// A last RELEASE with nothing owed commits nothing: the file was only read, its FLUSH committed
// all, or a utimes after the write committed it with the mtime it set, which stays.
func TestALastReleaseWithNothingOwedCommitsNothing(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := flushed(h)
	const set = int64(1e18)
	h.ok(h.write(ino, fh, 0, words(2, 0, 64)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMtime, Mtime: uint64(set / 1e9)}}))
	r := h.open(ino).Fh
	for _, f := range []uint64{fh, r} {
		h.held = true
		h.sync(fuseproto.OpRelease, ino, f)
		if len(h.sent) != 0 {
			t.Fatalf("a close with nothing owed sent %d Txns", len(h.sent))
		}
		h.held = false
		h.finish()
	}
	if a := h.attr(ino); a.Mtime != set {
		t.Fatalf("the mtime a utimes set after the write is %d after the close, not %d", a.Mtime, set)
	}
}

// A last RELEASE whose commit meets a purge waits for it with the open registered, so the
// truncate's drain finds the mount and cuts the write: the close does not raise the size over it.
// An OPEN on the node meanwhile is answered.
func TestALastReleaseWaitsForAPendingPurge(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := flushed(h)
	h.ok(h.write(ino, fh, 64, words(2, 64, 64)))
	h.truncatedElsewhere(ino)
	h.held = true
	u := h.sync(fuseproto.OpRelease, ino, fh)
	h.settle()
	h.ok(u)
	if len(h.regs) != 0 {
		t.Fatalf("the close gave up its open with the purge pending: %d registrations", len(h.regs))
	}
	open := h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: ino})
	h.settle()
	o, err := fuseproto.DecodeOpen(h.ok(open))
	if err != nil {
		t.Fatal(err)
	}
	h.m.Drain(&h.ctx, h.ask(ino), &h.out)
	h.serve()
	h.settle()
	h.purgeEnds(ino)
	for h.pollOnce() {
	}
	h.held = false
	h.finish()
	h.ok(h.sync(fuseproto.OpRelease, ino, o.Fh))
	if a := h.attr(ino); a.Size != 64 {
		t.Fatalf("a close raised the size to %d over the bytes a truncate to 64 cut", a.Size)
	}
}

// A last RELEASE whose commit fails gives up the claim and deregisters: no handle is left to tell,
// so the mount counts the file and says why, once. The next open on the node shows the stored size.
func TestALastReleaseWhoseCommitFailsLetsGo(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := flushed(h)
	h.ok(h.write(ino, fh, 64, words(2, 64, 64)))
	h.held = true
	u := h.sync(fuseproto.OpRelease, ino, fh)
	h.refuse(meta.ErrHalted, false)
	h.held = false
	h.finish()
	h.ok(u)
	h.wantRegs(meta.RegRelease)
	h.wantLost(ino)
	h.open(ino)
	if got := h.getattrSize(ino); got != 64 {
		t.Fatalf("after a close whose commit failed the node shows size %d, not the stored 64", got)
	}
}

// release sends the RELEASE of a handle opened to read and write.
func (h *mount) release(ino, fh uint64) uint64 {
	return h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh, Flags: 2})
}

// flushRefused answers the one chunk write h holds with ENOSPC's status, then everything else.
func (h *mount) flushRefused() {
	h.t.Helper()
	h.settleReads()
	if len(h.chunks) != 1 {
		h.t.Fatalf("%d chunk writes sent", len(h.chunks))
	}
	c := h.chunks[0]
	h.chunks = nil
	h.m.ChunkDone(&h.ctx, &chunkstore.Completion{Token: c.Token, Off: c.Off, Status: chunkstore.StatusNoSpace, Buf: core.NoBuf}, &h.out)
	h.serve()
	h.finish()
}

// The bytes a closed file's buffer lost, its flush refused by the disk, are counted, as no handle is
// left to be told, and raise no size: the file ends where the writes that landed do, those past the
// committed size included, whether or not a program that only reads has it open.
func TestAFailedFlushOfAClosedFilesBufferIsCounted(t *testing.T) {
	for _, c := range []struct {
		name         string
		through, end uint64
		reader       bool
	}{{"nothing landed", 0, 64, false}, {"a write before it landed", 64, 128, false}, {"a reader stays", 64, 128, true}} {
		h := newMount(t, Config{})
		ino, fh := flushed(h)
		if c.reader {
			h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: ino}))
		}
		if c.through != 0 {
			h.ok(h.write(ino, fh, 64, words(2, 64, int(c.through))))
		}
		h.m.cfg.Grants, h.m.cfg.WriteBack = granted(0, 16), 1<<20
		h.ok(h.write(ino, fh, 256, words(3, 256, 64)))
		h.held = true
		h.ok(h.release(ino, fh))
		h.flushRefused()
		if a := otherNode(h).attr(ino); a.Size != c.end {
			t.Errorf("%s: size %d after the close, not %d", c.name, a.Size, c.end)
		}
		if got := h.getattrSize(ino); got != c.end {
			t.Errorf("%s: the node shows size %d, not %d", c.name, got, c.end)
		}
		h.wantLost(ino)
	}
}

// A flush that fails while only a mapping keeps the file open is counted at the RELEASE, which no FLUSH
// comes before: the handle was told, its process never. One a FLUSH reported to is not, nor one whose
// file another writer has open, which hears at its own close.
func TestALossNoFlushTookIsCountedAtTheRelease(t *testing.T) {
	for _, c := range []struct {
		name        string
		told, other bool
		want        int
	}{{"a mapping", false, false, 1}, {"told", true, false, 0}, {"another writer", false, true, 0}} {
		h := newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
		ino, fh := flushed(h)
		var ofh uint64
		if c.other {
			ofh = h.open(ino).Fh
		}
		h.ok(h.write(ino, fh, 64, words(2, 64, 64)))
		h.held = true
		h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Size: 64})
		h.flushRefused()
		h.wantLost()
		if c.told {
			h.errno(h.sync(fuseproto.OpFlush, ino, fh), ENOSPC)
		}
		h.ok(h.release(ino, fh))
		if len(h.m.losses) != c.want {
			t.Errorf("%s: %d losses counted at the RELEASE, want %d", c.name, len(h.m.losses), c.want)
		}
		if c.other {
			h.errno(h.sync(fuseproto.OpFlush, ino, ofh), ENOSPC)
			h.ok(h.release(ino, ofh))
			h.wantLost()
		}
	}
}

// A write through the chunks that lands while a closed file's buffer holds bytes, or while their flush
// is on its way, still counts once that flush fails.
func TestAWriteThatLandsBesideAFailedFlushKeepsItsSize(t *testing.T) {
	for _, during := range []bool{false, true} {
		h := newMount(t, Config{})
		ino, fh := flushed(h)
		h.held = true
		h.write(ino, fh, 64, words(2, 64, 64))
		through := h.chunks
		h.chunks = nil
		h.m.cfg.Grants, h.m.cfg.WriteBack = granted(0, 16), 1<<20
		h.write(ino, fh, 256, words(3, 256, 64))
		h.settleReads()
		if !during {
			h.answerChunk(through[0])
			h.serve()
		}
		h.ok(h.release(ino, fh))
		h.settleReads()
		if during {
			h.answerChunk(through[0])
			h.serve()
		}
		h.flushRefused()
		if a := h.attr(ino); a.Size != 128 {
			t.Errorf("landed during the flush %v: size %d, not 128", during, a.Size)
		}
		h.wantLost(ino)
	}
}

// A fence that finds a closed file's flush on its way counts the file once, and none a program still
// has open, which hears of it.
func TestAFlushAFenceEndsIsCountedOnce(t *testing.T) {
	for _, closed := range []bool{true, false} {
		h := newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
		ino, fh := flushed(h)
		h.ok(h.write(ino, fh, 64, words(2, 64, 64)))
		h.held = true
		want := []uint64{ino}
		if closed {
			h.ok(h.release(ino, fh))
		} else {
			h.sync(fuseproto.OpFsync, ino, fh)
			want = nil
		}
		h.settleReads()
		h.m.SetSession(8, &h.out)
		h.serve()
		h.flushRefused()
		h.wantLost(want...)
	}
}

// A writer's loss is counted though a process that only reads has the file open: that one wrote
// nothing, and its close is the only call to hear.
func TestALossOnlyAReaderIsLeftToHearIsCounted(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := flushed(h)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: ino}))
	h.ok(h.write(ino, fh, 64, words(2, 64, 64)))
	h.held = true
	h.ok(h.release(ino, fh))
	h.refuse(meta.ErrHalted, false)
	h.finish()
	h.wantLost(ino)
}

// A fence of the session while a last RELEASE commits ends it with nothing committed or
// deregistered, as the owner closes the session's opens itself.
func TestAFenceDuringALastReleasesCommitEndsIt(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := flushed(h)
	h.ok(h.write(ino, fh, 64, words(2, 64, 64)))
	h.truncatedElsewhere(ino)
	h.held = true
	u := h.sync(fuseproto.OpRelease, ino, fh)
	h.settle()
	h.m.SetSession(8, &h.out)
	h.serve()
	for h.pollOnce() {
	}
	h.settle()
	h.ok(u)
	if a := h.attr(ino); len(h.regs) != 0 || a.Size != 64 {
		t.Fatalf("a close of a fenced session registered %d times and left size %d", len(h.regs), a.Size)
	}
	h.wantLost(ino)
}

// A last RELEASE whose commit gets no answer, its owner gone, keeps an OPEN of the file on the node
// waiting, which needs the owner too, until the session's fence: then the OPEN is answered, EIO as
// any the fence found in hand, and the next one is served. The kernel has the RELEASE's reply at once.
func TestAnOwnerGoneDuringALastReleaseHangsNothingPastTheFence(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := flushed(h)
	h.ok(h.write(ino, fh, 64, words(2, 64, 64)))
	h.held = true
	u := h.sync(fuseproto.OpRelease, ino, fh)
	h.settleReads()
	commit := h.takeSent()
	open := h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: ino})
	h.settleReads()
	h.ok(u)
	if len(commit) != 1 || h.replied(open) {
		t.Fatalf("with %d commits unanswered the open was answered", len(commit))
	}
	h.m.SetSession(8, &h.out)
	h.m.TxnDone(&h.ctx, commit[0].Token, nil, meta.ErrFenced, &h.out)
	h.serve()
	h.finish()
	h.errno(open, EIO)
	h.open(ino)
	if n := h.m.Pending(); n != 0 {
		t.Fatalf("%d requests still in hand", n)
	}
}

// A daemon that dies before a file's last RELEASE, or while it commits, leaves the commit to its
// successor: the kernel sends no answered RELEASE again, so the state names the handle and the
// commit it owes. One whose reply the crash cut is sent again and answered, releasing it once. A
// reader the node keeps open changes none of it.
func TestASuccessorCommitsALastReleaseItsPredecessorLeft(t *testing.T) {
	for _, sent := range []bool{false, true} {
		for _, again := range []bool{false, sent} {
			for _, reader := range []bool{false, true} {
				h := newMount(t, Config{})
				ino, fh := flushed(h)
				regs := []byte{meta.RegRelease}
				if reader {
					h.open(ino)
					h.regs, regs = nil, nil
				}
				other := otherNode(h)
				pages := other.mtime(ino)
				h.ok(h.write(ino, fh, 0, words(2, 0, 64)))
				r := fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh, Flags: 2}
				if sent {
					h.held = true
					r.Unique = h.send(r)
					h.ok(r.Unique)
					h.held = false
				}
				h.successor(h.m.Handles(nil), nil)
				switch {
				case again:
					h.ok(h.resend(r))
				case !sent:
					h.ok(h.send(r))
				}
				h.finish()
				if other.mtime(ino) == pages {
					t.Errorf("RELEASE sent %v, again %v, beside a reader %v: the mtime did not move", sent, again, reader)
				}
				h.wantRegs(regs...)
				if n := h.m.Pending(); n != 0 || h.m.handles[fh] != nil {
					t.Errorf("RELEASE sent %v, again %v, beside a reader %v: %d requests in hand, handle %+v", sent, again, reader, n, h.m.handles[fh])
				}
			}
		}
	}
}

// A daemon that dies with a closed file's bytes in its buffer loses them with nobody to tell, so its
// successor counts the file; with a process still at the file, that one's next fsync says so instead.
func TestASuccessorCountsWhatItsPredecessorsCrashTookFromAClosedFile(t *testing.T) {
	for _, reader := range []bool{false, true} {
		h := newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
		ino, fh := flushed(h)
		var r uint64
		if reader {
			r = h.open(ino).Fh
		}
		h.ok(h.write(ino, fh, 64, words(2, 64, 64)))
		h.held = true
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh, Flags: 2}))
		h.held = false
		h.successor(h.m.Handles(nil), nil)
		h.finish()
		if reader {
			h.wantLost()
			h.errno(h.sync(fuseproto.OpFsync, ino, r), EIO)
			continue
		}
		h.wantLost(ino)
	}
}

// releasesBehindAPurge sends n RELEASEs whose commits wait for a purge that never ends, and returns
// how many the kernel has the reply of.
func releasesBehindAPurge(t *testing.T, n int, p plants) (h *mount, answered int) {
	h = newMount(t, Config{})
	h.m.plant = p
	type open struct{ ino, fh uint64 }
	var files []open
	for i := range n {
		ino, fh := h.create(meta.RootInode, "f"+string(rune('0'+i)))
		h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
		h.ok(h.sync(fuseproto.OpFlush, ino, fh))
		h.ok(h.write(ino, fh, 64, words(2, 64, 64)))
		h.truncatedElsewhere(ino)
		files = append(files, open{ino, fh})
	}
	h.held = true
	for _, f := range files {
		u := h.sync(fuseproto.OpRelease, f.ino, f.fh)
		h.settle()
		if h.replied(u) {
			answered++
		}
	}
	if got := h.m.Pending(); got < n {
		t.Fatalf("%d requests in hand, not a commit for each of %d files", got, n)
	}
	return h, answered
}

// The kernel has the reply of each RELEASE though a purge that never ends holds its commit: it
// keeps maxBackground requests at the daemon, RELEASEs and every file's buffered WRITEs together.
func TestReleasesBehindAStuckPurgeHoldNoRequestOfTheKernels(t *testing.T) {
	const n = maxBackground + 1
	if _, answered := releasesBehindAPurge(t, n, plants{}); answered != n {
		t.Errorf("%d of %d RELEASEs answered", answered, n)
	}
	if _, answered := releasesBehindAPurge(t, n, plants{releaseWaits: true}); answered != 0 {
		t.Errorf("planted, %d of %d RELEASEs answered", answered, n)
	}
}

// A commit of the mount's own that waits, which carries no replay key, keeps no replay record of the
// requests answered since: the next one's Txn drops them.
func TestAWaitingOwnCommitKeepsNoReplayRecord(t *testing.T) {
	h, _ := releasesBehindAPurge(t, 1, plants{})
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: meta.RootInode, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o700}})
	h.settleReads()
	i := slices.IndexFunc(h.sent, func(s TxnSend) bool { return s.Txn.Replay != nil })
	if i < 0 {
		t.Fatal("the chmod sent no Txn with a replay key")
	}
	if got := h.sent[i].Txn.Oldest; got != u {
		t.Errorf("the chmod, request %d, drops the records below %d", u, got)
	}
}

// catBehindAPurge runs cat(1)'s calls on a file whose last RELEASE's commit waits for a purge that
// never ends, OPEN, GETATTR through the handle, READ, FLUSH, RELEASE, and returns the first the
// kernel gets no reply of, "" for none.
func catBehindAPurge(t *testing.T, p plants) (h *mount, ino, writer uint64, waits string) {
	h = newMount(t, Config{})
	h.m.plant = p
	ino, fh := flushed(h)
	h.ok(h.write(ino, fh, 64, words(2, 64, 64)))
	h.truncatedElsewhere(ino)
	writer = h.open(ino).Fh
	h.held = true
	turn := func() {
		h.settle()
		h.chunksLand()
		h.settle()
		for range 3 {
			h.pollOnce()
		}
	}
	h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh, Flags: 2})
	turn()
	ofh := uint64(0)
	for _, c := range []struct {
		name string
		r    fuseproto.Request
	}{{"OPEN", fuseproto.Request{Opcode: fuseproto.OpOpen}},
		{"GETATTR", fuseproto.Request{Opcode: fuseproto.OpGetattr, OpFlags: fuseproto.GetattrFh}},
		{"READ", fuseproto.Request{Opcode: fuseproto.OpRead, Size: 4096}},
		{"FLUSH", fuseproto.Request{Opcode: fuseproto.OpFlush}}, {"RELEASE", fuseproto.Request{Opcode: fuseproto.OpRelease}}} {
		c.r.NodeID, c.r.Fh = ino, ofh
		u := h.send(c.r)
		turn()
		if !h.replied(u) {
			return h, ino, writer, c.name
		}
		if c.r.Opcode == fuseproto.OpOpen {
			o, err := fuseproto.DecodeOpen(h.ok(u))
			if err != nil {
				t.Fatal(err)
			}
			ofh = o.Fh
		}
	}
	return h, ino, writer, ""
}

// While a last RELEASE's commit waits for a pending purge, each call of cat(1) on the file on this
// node is answered. The FLUSH of a handle that could write waits, though no WRITE named it: a
// mapping's names any.
func TestACatOfAFileWhoseReleaseWaitsForAPurgeIsAnswered(t *testing.T) {
	h, ino, w, waits := catBehindAPurge(t, plants{})
	if waits != "" {
		t.Errorf("%s waits for the purge too", waits)
	}
	if u := h.sync(fuseproto.OpFlush, ino, w); h.replied(u) {
		t.Error("the FLUSH of a handle that could write is answered with the file's commit owed")
	}
	if _, _, _, waits = catBehindAPurge(t, plants{readersWait: true}); waits != "FLUSH" {
		t.Errorf("planted, %q waits for the purge, not the FLUSH", waits)
	}
}

// Planted, a state that forgets what a RELEASE already answered owes leaves its write to no commit:
// another node's mtime does not move.
func TestPlantedStateForgettingAnOwedReleaseLosesTheMtime(t *testing.T) {
	h := newMount(t, Config{})
	h.m.plant.unheldForgets = true
	ino, fh := flushed(h)
	other := otherNode(h)
	pages := other.mtime(ino)
	h.ok(h.write(ino, fh, 0, words(2, 0, 64)))
	h.held = true
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh, Flags: 2}))
	h.held = false
	h.successor(h.m.Handles(nil), nil)
	h.finish()
	if other.mtime(ino) != pages {
		t.Error("the planted bug kept close-to-open")
	}
}

// Of two closes at once the later is the last: it commits what a write between them left, though
// the first's commit was in flight.
func TestAWriteThroughAnotherHandleDuringALastReleasesCommitIsCommitted(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := flushed(h)
	h.ok(h.write(ino, fh, 0, words(2, 0, 64)))
	h.held = true
	u := h.sync(fuseproto.OpRelease, ino, fh)
	open := h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: ino})
	h.settleReads()
	h.held = false
	if !h.replied(open) {
		h.finish()
	}
	o, err := fuseproto.DecodeOpen(h.ok(open))
	if err != nil {
		t.Fatal(err)
	}
	h.held = true
	w := h.write(ino, o.Fh, 64, words(3, 64, 64))
	h.chunksLand()
	h.held = false
	h.finish()
	h.ok(w)
	h.ok(u)
	h.ok(h.sync(fuseproto.OpRelease, ino, o.Fh))
	if a := h.attr(ino); a.Size != 128 {
		t.Fatalf("size %d after both closes, not 128", a.Size)
	}
}

// The mounts' run whose processes close half their files with no FLUSH keeps its invariants: the
// next open on either node reads what such a close's file was written with.
func TestAMountsHistoriesKeepTheirInvariantsClosingSilently(t *testing.T) {
	var full fullTally
	seeds.Run(t, 1, 10, func(seed uint64) {
		r := newDrawnRun(t, seed, plants{})
		r.silent, r.writeBack = true, seed%2 == 0
		if err := r.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		full.add(r)
	})
	full.atLeast(t, 1100, 1, 0)
}

// Planted, a last RELEASE that ends the claim on the writes no flush committed breaks close-to-open.
func TestPlantedReleaseDroppingItsWritesFailsTheSilentRun(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	if !seeds.Catch(t, &budget, 0, seeds.For(1, 59), func(seed uint64) (bool, error) {
		r := newFSRun(t, seed, plants{releaseDropsWrites: true})
		r.silent = true
		r.inv.Only(invCloseToOpen)
		return breaks(r.run(), invCloseToOpen)
	}) {
		t.Errorf("the scan broke no %q", invCloseToOpen)
	}
}
