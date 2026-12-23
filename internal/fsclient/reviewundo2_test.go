package fsclient

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// "Writers on several nodes can overshoot a PVC's size by a few seconds' writes" (guarantees.md): node A
// writes three quarters of the volume and does not fsync; 10 sums later node B may not write as much again.
func TestReviewAnotherNodesDirectGrowthCountsInTheVolumesSize(t *testing.T) {
	const chunks = 80
	for _, direct := range []bool{false, true} {
		cfg := Config{Size: chunks * core.ChunkSize}
		a := newMount(t, cfg)
		a.ctx.Now = 1
		b := otherNode(a)
		b.m.cfg.Size = cfg.Size
		at := func(h *mount, ino, fh, c uint64) uint64 {
			r := fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Offset: (c+1)*core.ChunkSize - pieceLen, Size: pieceLen, Data: words(5, 0, pieceLen)}
			if direct {
				r.Flags = openDirect
			}
			return h.send(r)
		}
		aino, afh := a.create(meta.RootInode, "a")
		for c := range uint64(chunks * 3 / 4) {
			a.ok(at(a, aino, afh, c))
		}
		b.unique += 1000
		bino, bfh := b.create(meta.RootInode, "b")
		wrote := 0
		for c := range uint64(chunks * 3 / 4) {
			b.ctx.Now += 10 * StatfsCache
			if e, _ := b.reply(at(b, bino, bfh, c)); e != 0 {
				break
			}
			wrote++
		}
		t.Logf("direct %t: A wrote %d of %d chunks, the file's committed size is %d; B then wrote %d", direct, chunks*3/4, chunks, a.attr(aino).Size/core.ChunkSize, wrote)
		if wrote > chunks/4+16 {
			t.Errorf("direct %t: the volume of %d chunks took %d", direct, chunks, chunks*3/4+wrote)
		}
	}
}

// A part of an undone call shows as the bytes of a later call of the same range that failed too, once
// another process's fsync commits that one's size: its own part there did not land.
func TestReviewALaterFailedCallShowsNoBytesOfAnUndoneOne(t *testing.T) {
	h, _, ino, fh, _ := sharedRanges(t)
	h.failDirect([]fuseproto.Request{directAt(ino, fh, pieceLen), directAt(ino, fh, 2*pieceLen)}, 1, 2)
	if e, _ := h.cut(ino, fh, pieceLen, CallWrite); e != 0 {
		t.Fatal(e)
	}
	two := []fuseproto.Request{directAt(ino, fh, pieceLen), directAt(ino, fh, 2*pieceLen)}
	for i := range two {
		two[i].Data = words(6, 0, pieceLen)
	}
	h.failDirect(two, 0, 1)
	h.ok(h.datasync(ino, fh))
	if d := h.data[ino][pieceLen : 2*pieceLen]; h.attr(ino).Size > pieceLen && !bytes.Equal(d, make([]byte, pieceLen)) {
		t.Errorf("size %d, and the part that failed reads as the call undone before it", h.attr(ino).Size)
	}
}

// A file no other node writes, its failed write() undone, its size told: a program's ftruncate through an
// io_uring, whose caller can't be told, is not the kernel's.
func TestReviewATruncateAfterAnUndoingAnsweredIsTheProgramsOwn(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(directAt(ino, fh, 0)))
	h.ok(h.send(directAt(ino, fh, pieceLen)))
	h.ok(h.datasync(ino, fh))
	h.failDirect(pieces(ino, fh, 2*pieceLen, words(3, 0, pieceLen)), 0, 1)
	if e, _ := h.cut(ino, fh, 2*pieceLen, CallWrite); e != 0 {
		t.Fatal(e)
	}
	h.getattrSize(ino)
	if e, _ := h.cutAlone(ino, fh, pieceLen); e != 0 {
		t.Errorf("answered %d", e)
	}
}

// The kernel's undoing of a call whose caller can't be told, an io_uring's write, on a file no other node writes.
func TestReviewAnUntoldUndoingOnAFileOfOneNode(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(directAt(ino, fh, 0)))
	h.ok(h.datasync(ino, fh))
	h.failDirect([]fuseproto.Request{directAt(ino, fh, pieceLen), directAt(ino, fh, 2*pieceLen)}, 1, 2)
	e, _ := h.cutAlone(ino, fh, pieceLen)
	if s := h.getattrSize(ino); e != 0 || s != pieceLen {
		t.Errorf("answered %d, the file is %d bytes, want %d as before the call", e, s, pieceLen)
	}
}

// A commit in flight as the call fails and is undone keeps what was acknowledged before.
func TestReviewAnUndoingBesideACommitInFlight(t *testing.T) {
	h, b, ino, fh, bfh := sharedRanges(t)
	h.ok(h.send(directAt(ino, fh, pieceLen)))
	b.ok(b.write(ino, bfh, 8*pieceLen, words(9, 0, pieceLen)))
	h.held = true
	sync := h.datasync(ino, fh)
	for len(h.sent) == 0 {
		rd := h.reads[0]
		h.reads = h.reads[1:]
		h.answerRead(rd)
		h.serve()
	}
	w := h.send(directAt(ino, fh, 2*pieceLen))
	if len(h.chunks) != 1 {
		t.Fatalf("%d chunk writes beside the commit", len(h.chunks))
	}
	h.m.ChunkDone(&h.ctx, &chunkstore.Completion{Token: h.chunks[0].Token, Status: chunkstore.StatusNoSpace, Buf: core.NoBuf}, &h.out)
	h.chunks = nil
	h.serve()
	h.errno(w, ENOSPC)
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: handleSize, Fh: fh, Size: 2 * pieceLen}})
	h.finishHeld(false)
	h.held = false
	for _, p := range h.openers {
		h.m.OpenerDone(&h.ctx, p.Token, &Creds{Call: CallWrite}, &h.out)
		h.serve()
	}
	h.ok(sync)
	h.ok(u)
	h.ok(h.datasync(ino, fh))
	if s, d := h.attr(ino).Size, h.data[ino]; s != 2*pieceLen || !bytes.Equal(d[pieceLen:2*pieceLen], words(5, pieceLen, pieceLen)) {
		t.Errorf("size %d, want %d, or the page acknowledged before the call is gone", s, 2*pieceLen)
	}
	b.ok(b.datasync(ino, bfh))
	h.wantPage("the other node's", ino, 8*pieceLen, 9)
}

// After an undoing that leaves nothing uncommitted the state a successor reads no longer says so.
func TestReviewAnUndoingLeavesNoLossInTheState(t *testing.T) {
	h, _, ino, fh, _ := sharedRanges(t)
	h.failDirect([]fuseproto.Request{directAt(ino, fh, pieceLen), directAt(ino, fh, 2*pieceLen)}, 1, 2)
	was := h.m.Handles(nil)[0].Lost
	h.m.changed = false
	if e, _ := h.cut(ino, fh, pieceLen, CallWrite); e != 0 {
		t.Fatal(e)
	}
	if now := h.m.Handles(nil)[0].Lost; was && !now && !h.m.changed {
		t.Error("the state written still lists the handle Lost: after a crash its next fsync fails EIO, though nothing acknowledged was lost")
	}
}
