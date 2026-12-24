package fsclient

import (
	"bytes"
	"cmp"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// failDirect sends rs, the WRITEs of one direct call, fails those from the i-th to before the j-th for
// want of space and answers the others.
func (h *mount) failDirect(rs []fuseproto.Request, i, j int) {
	h.t.Helper()
	h.held = true
	var us []uint64
	for _, r := range rs {
		us = append(us, h.send(r))
	}
	for len(h.reads) > 0 {
		rd := h.reads[0]
		h.reads = h.reads[1:]
		h.answerRead(rd)
		h.serve()
	}
	if len(h.chunks) != len(rs) {
		h.t.Fatalf("%d chunk writes for %d WRITEs", len(h.chunks), len(rs))
	}
	slices.SortFunc(h.chunks, func(a, b ChunkCall) int { return cmp.Compare(a.Off, b.Off) })
	for _, c := range h.chunks[i:j] {
		h.m.ChunkDone(&h.ctx, &chunkstore.Completion{Token: c.Token, Status: chunkstore.StatusNoSpace, Buf: core.NoBuf}, &h.out)
	}
	h.chunks = slices.Delete(h.chunks, i, j)
	h.serve()
	h.finishHeld(false)
	h.held = false
	for n, u := range us {
		if errno, _ := h.reply(u); (errno == int32(ENOSPC)) != (n >= i && n < j) {
			h.t.Fatalf("WRITE %d answered %d", n, errno)
		}
	}
}

// cut sends a SETATTR of size through fh by a thread that waits in call, the purge it leaves run, and
// returns its answer and the file's size.
func (h *mount) cut(ino, fh, size uint64, call Call) (int32, uint64) {
	h.t.Helper()
	h.call = call
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: handleSize, Fh: fh, Size: size}})
	h.punch(ino, h.m.key(nil, ino, meta.SlotPurge, nil))
	errno, _ := h.reply(u)
	return errno, h.attr(ino).Size
}

func directAt(ino, fh, off uint64) fuseproto.Request {
	r := pieces(ino, fh, off, words(5, int64(off), pieceLen))[0]
	r.Flags &^= openAppend
	return r
}

// sharedLog is a file of one page of node A's, whose kernel holds that size, then one of node B's, both
// committed, then, with own, one A appended under the lock it holds, acknowledged, not committed.
func sharedLog(t *testing.T, cfg Config, own bool) (h *mount, ino, fh uint64) {
	h = newMount(t, cfg)
	h.ctx.Now = 1
	ino, fh = h.create(meta.RootInode, "log")
	h.ok(h.write(ino, fh, 0, words(1, 0, pieceLen)))
	h.ok(h.datasync(ino, fh))
	b := otherNode(h)
	bfh := b.open(ino).Fh
	b.ok(b.write(ino, bfh, pieceLen, words(9, 0, pieceLen)))
	b.ok(b.datasync(ino, bfh))
	h.ctx.Now += StatfsCache
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	if own {
		h.ok(h.send(pieces(ino, fh, pieceLen, words(2, 0, pieceLen))[0]))
	}
	return
}

// wantLog commits the file and wants the pages of sharedLog's calls at its start, and it want bytes long.
func (h *mount) wantLog(name string, ino, fh, want uint64) {
	h.t.Helper()
	h.ok(h.datasync(ino, fh))
	size, d := h.attr(ino).Size, h.data[ino]
	for i, call := range []uint64{1, 9, 2} {
		if at := uint64(i) * pieceLen; at < want && (uint64(len(d)) < at+pieceLen || !bytes.Equal(d[at:at+pieceLen], words(call, 0, pieceLen))) {
			h.t.Errorf("%s: page %d is not call %d's", name, i, call)
		}
	}
	if size != want {
		h.t.Errorf("%s: size %d, want %d", name, size, want)
	}
}

// The kernel undoes a direct call that failed past the size it holds by a truncate to that size: it
// takes away the call's own bytes, whatever parts of it failed, on one handle or another, for a full
// volume or a full pool, and none that another node committed or that this node acknowledged
// before. So does one of a call that failed before the kernel sent a WRITE of it.
func TestTheKernelsUndoingOfAFailedDirectCallCutsThatCallAlone(t *testing.T) {
	for _, tc := range []struct {
		name  string
		own   bool
		full  bool
		fails func(h *mount, ino, fh, off uint64)
	}{
		{name: "the first part", fails: func(h *mount, ino, fh, off uint64) {
			h.failDirect(pieces(ino, fh, off, words(3, 0, 3*pieceLen)), 0, 1)
		}},
		{name: "the last part", fails: func(h *mount, ino, fh, off uint64) {
			h.failDirect(pieces(ino, fh, off, words(3, 0, 3*pieceLen)), 2, 3)
		}},
		{name: "the last part, after an append", own: true, fails: func(h *mount, ino, fh, off uint64) {
			h.failDirect(pieces(ino, fh, off, words(3, 0, 3*pieceLen)), 2, 3)
		}},
		{name: "through another handle, after an append", own: true, fails: func(h *mount, ino, _, off uint64) {
			h.failDirect(pieces(ino, h.open(ino).Fh, off, words(3, 0, 2*pieceLen)), 1, 2)
		}},
		{name: "each part before the next is sent, the volume full", own: true, full: true, fails: func(h *mount, ino, fh, off uint64) {
			for _, r := range pieces(ino, fh, off, words(3, 0, 3*pieceLen)) {
				h.errno(h.send(r), ENOSPC)
			}
		}},
		{name: "all parts, in two batches", own: true, fails: func(h *mount, ino, fh, off uint64) {
			rs := pieces(ino, fh, off, words(3, 0, 4*pieceLen))
			h.failDirect(rs[:2], 0, 2)
			h.failDirect(rs[2:], 0, 2)
		}},
		{name: "the second batch, the first landed", own: true, fails: func(h *mount, ino, fh, off uint64) {
			rs := pieces(ino, fh, off, words(3, 0, 4*pieceLen))
			h.ok(h.send(rs[0]))
			h.ok(h.send(rs[1]))
			h.failDirect(rs[2:], 0, 2)
		}},
		{name: "before a WRITE was sent", fails: func(*mount, uint64, uint64, uint64) {}},
		{name: "before a WRITE was sent, after an append", own: true, fails: func(*mount, uint64, uint64, uint64) {}},
	} {
		cfg, off, want := Config{}, uint64(pieceLen), uint64(2*pieceLen)
		if tc.full {
			cfg.Size = 3*pieceLen + 100
		}
		if tc.own {
			off, want = off+pieceLen, want+pieceLen
		}
		h, ino, fh := sharedLog(t, cfg, tc.own)
		for range 2 {
			tc.fails(h, ino, fh, off)
			if errno, _ := h.cut(ino, fh, off, CallWrite); errno != 0 {
				t.Errorf("%s: the kernel's truncate answered %d", tc.name, errno)
			}
			h.wantLog(tc.name, ino, fh, want)
			off = want
		}
	}
}

// The kernel's undoing names a size from before another node emptied the log: it does not grow the file.
func TestTheKernelsUndoingGrowsNoFile(t *testing.T) {
	h, ino, fh := sharedLog(t, Config{}, false)
	b := otherNode(h)
	b.unique += 100 // sharedLog's other node sent the ones before under the same session
	if errno, _ := b.cut(ino, b.open(ino).Fh, 8, CallTruncate); errno != 0 {
		t.Fatalf("the other node's truncate answered %d", errno)
	}
	if errno, size := h.cut(ino, fh, 2*pieceLen, CallWrite); errno != 0 || size != 8 {
		t.Errorf("answered %d, size %d, want 8", errno, size)
	}
	if errno, size := h.cut(ino, fh, 2*pieceLen, CallTruncate); errno != 0 || size != 2*pieceLen {
		t.Errorf("a program's ftruncate answered %d, size %d, want %d", errno, size, 2*pieceLen)
	}
}

// So it is for a write at an offset, and across a restart between the failure and the truncate, where
// parts that landed may stay but nothing committed goes.
func TestTheKernelsUndoingCutsNothingCommittedAcrossARestart(t *testing.T) {
	for _, app := range []bool{true, false} {
		for _, restarts := range []bool{false, true} {
			for _, call := range []Call{CallWrite, CallUnknown} {
				h, ino, fh := sharedLog(t, Config{}, false)
				rs := pieces(ino, fh, pieceLen, words(3, 0, 3*pieceLen))
				if !app {
					// Past B's page, where it writes over nothing.
					rs = []fuseproto.Request{directAt(ino, fh, 2*pieceLen), directAt(ino, fh, 3*pieceLen)}
				}
				h.failDirect(rs, len(rs)-1, len(rs))
				if restarts {
					h.successor(h.m.Handles(nil), h.m.Locks(nil))
					h.send(rs[0])
				}
				_, size := h.cut(ino, fh, pieceLen, call)
				if size < 2*pieceLen || !bytes.Equal(h.data[ino][pieceLen:2*pieceLen], words(9, 0, pieceLen)) {
					t.Errorf("append %t, restart %t, call %d: size %d, another node's page cut", app, restarts, call, size)
				}
				if !restarts && call == CallWrite && size != 2*pieceLen {
					t.Errorf("append %t: size %d, want %d", app, size, 2*pieceLen)
				}
			}
		}
	}
}

// Each of three direct writes of one node alone that fail leaves the size it found, though each raised
// alloc_end, the first two after a part of them landed. The bytes are zeros, so no gap over them is settled.
func TestAFailedDirectWriteOfOneNodeLeavesTheSize(t *testing.T) {
	t.Run("O_DIRECT", func(t *testing.T) { failedDirectWriteLeavesTheSize(t, false) })
	t.Run("a direct handle", func(t *testing.T) { failedDirectWriteLeavesTheSize(t, true) })
}

func failedDirectWriteLeavesTheSize(t *testing.T, handle bool) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.m.handles[fh].direct = handle
	start := uint64(core.ChunkSize - pieceLen)
	h.ok(h.write(ino, fh, 0, words(1, 0, pieceLen)))
	h.ok(h.write(ino, fh, start-pieceLen, words(1, 0, pieceLen)))
	h.ok(h.datasync(ino, fh))
	zeros := func(off uint64) fuseproto.Request {
		r := directAt(ino, fh, off)
		r.Data = make([]byte, pieceLen)
		if handle {
			r.Flags &^= openDirect
		}
		return r
	}
	for call, tc := range []struct {
		lands bool
		fails uint64
	}{{true, 1}, {true, 2}, {false, 4}} {
		if tc.lands {
			h.ok(h.send(zeros(start)))
		}
		h.held = true
		sent := len(h.txns)
		u := h.send(zeros(tc.fails * core.ChunkSize))
		for len(h.reads)+len(h.sent) > 0 || len(h.chunks) > 0 && h.chunks[0].Read {
			switch {
			case len(h.reads) > 0:
				rd := h.reads[0]
				h.reads = h.reads[1:]
				h.answerRead(rd)
			case len(h.sent) > 0:
				s := h.sent[0]
				h.sent = h.sent[1:]
				h.answerTxn(s)
			default:
				c := h.chunks[0]
				h.chunks = h.chunks[1:]
				h.answerChunk(c)
			}
			h.serve()
		}
		if len(h.chunks) != 1 || len(h.txns) == sent {
			t.Fatalf("call %d: %d chunk writes in hand after %d raises", call, len(h.chunks), len(h.txns)-sent)
		}
		h.m.ChunkDone(&h.ctx, &chunkstore.Completion{Token: h.chunks[0].Token, Status: chunkstore.StatusNoSpace, Buf: core.NoBuf}, &h.out)
		h.chunks, h.held = nil, false
		h.serve()
		h.errno(u, ENOSPC)
		if errno, _ := h.cut(ino, fh, start, CallWrite); errno != 0 {
			t.Errorf("call %d: answered %d", call, errno)
		}
		h.ok(h.datasync(ino, fh))
		if size := h.attr(ino).Size; size != start {
			t.Errorf("call %d: size %d after it failed, want %d", call, size, start)
		}
	}
}

// A failed write that the kernel undid is over: a truncate of an untold caller after it is the program's
// own, and the state a successor reads says no more that an uncommitted write could be lost.
func TestAnUndoneDirectWriteLeavesNothingBehind(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(directAt(ino, fh, 0)))
	h.ok(h.send(directAt(ino, fh, pieceLen)))
	h.ok(h.datasync(ino, fh))
	h.failDirect([]fuseproto.Request{directAt(ino, fh, 2*pieceLen), directAt(ino, fh, 3*pieceLen)}, 1, 2)
	if !h.m.Handles(nil)[0].Lost {
		t.Fatal("no part of the call is uncommitted")
	}
	h.m.changed = false
	if errno, _ := h.cut(ino, fh, 2*pieceLen, CallWrite); errno != 0 {
		t.Fatalf("the undoing answered %d", errno)
	}
	if h.m.Handles(nil)[0].Lost || !h.m.changed {
		t.Error("the state as last written lists a loss")
	}
	h.getattrSize(ino)
	if errno, size := h.cut(ino, fh, pieceLen, CallUnknown); errno != 0 || size != pieceLen {
		t.Errorf("the program's truncate answered %d, size %d, want %d", errno, size, pieceLen)
	}
}

// A stat during a failing append told the kernel a larger size, which its truncate then names: a part
// that landed may stay, and all acknowledged before does.
func TestAStatDuringAFailedAppendCostsNoAcknowledgedByte(t *testing.T) {
	h, ino, fh := sharedLog(t, Config{}, true)
	h.failDirect(pieces(ino, fh, 2*pieceLen, words(3, 0, 4*pieceLen)), 3, 4)
	if errno, _ := h.cut(ino, fh, 3*pieceLen, CallWrite); errno != 0 {
		t.Errorf("answered %d", errno)
	}
	h.ok(h.datasync(ino, fh))
	if size := h.attr(ino).Size; size < 3*pieceLen {
		t.Errorf("size %d", size)
	}
	if d := h.data[ino]; !bytes.Equal(d[pieceLen:2*pieceLen], words(9, 0, pieceLen)) || !bytes.Equal(d[2*pieceLen:3*pieceLen], words(2, 0, pieceLen)) {
		t.Error("bytes acknowledged before the call are gone")
	}
}

// A program's ftruncate cuts all it asks for, whatever failed before it: to the size the kernel holds or
// another, by a process that shares the open file of one killed in its write, whose kernel sent
// no truncate, and after a restart.
func TestAProgramsTruncateAfterAFailedDirectWriteCutsAsAsked(t *testing.T) {
	for _, app := range []bool{true, false} {
		for _, restarts := range []bool{false, true} {
			for _, size := range []uint64{0, pieceLen / 2, pieceLen, 2 * pieceLen} {
				h, ino, fh := sharedLog(t, Config{}, false)
				r := pieces(ino, fh, pieceLen, words(3, 0, pieceLen))
				if !app {
					r[0].Flags &^= openAppend
				}
				h.failDirect(r, 0, 1)
				if restarts {
					h.successor(h.m.Handles(nil), h.m.Locks(nil))
				}
				if errno, got := h.cut(ino, fh, size, CallTruncate); errno != 0 || got != size {
					t.Errorf("append %t, restart %t: ftruncate to %d answered %d and left %d bytes", app, restarts, size, errno, got)
				}
			}
		}
	}
}

// A truncate through a direct handle whose caller can't be told fails if it would cut bytes the
// kernel was not told of, as its own might, until a stat tells it; no other does.
func TestATruncateOfAnUntoldCallerFailsUntilTheKernelKnowsTheSize(t *testing.T) {
	h, ino, fh := sharedLog(t, Config{}, false)
	h.ok(h.send(directAt(ino, fh, 0)))
	for range 2 {
		if errno, _ := h.cutAlone(ino, fh, 0); errno != int32(EIO) {
			t.Fatalf("a truncate that may be the kernel's answered %d", errno)
		}
	}
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}))
	if errno, size := h.cut(ino, fh, 8, CallUnknown); errno != 0 || size != 8 {
		t.Errorf("once the kernel knew the size: answered %d, size %d", errno, size)
	}

	h, ino, fh = sharedLog(t, Config{}, false)
	if errno, size := h.cut(ino, fh, 8, CallUnknown); errno != 0 || size != 8 {
		t.Errorf("through a handle without O_DIRECT: answered %d, size %d", errno, size)
	}
}

// A truncate of an untold caller that takes away nothing the kernel was not told of is taken as asked:
// one that grows the file, also after a failed write; one of the node's own bytes; and so after the
// node itself cut what another had committed.
func TestATruncateOfAnUntoldCallerOfTheNodesOwnBytesIsTaken(t *testing.T) {
	for _, fails := range []bool{false, true} {
		h, ino, fh := sharedLog(t, Config{}, false)
		h.ok(h.send(directAt(ino, fh, 0)))
		if fails {
			h.failDirect(pieces(ino, fh, pieceLen, words(3, 0, pieceLen)), 0, 1)
		}
		if errno, size := h.cut(ino, fh, 3*pieceLen, CallUnknown); errno != 0 || size != 3*pieceLen {
			t.Errorf("a write failed %t: growing it answered %d, size %d, want %d", fails, errno, size, 3*pieceLen)
		}
		if errno, _ := h.cutAlone(ino, fh, 8); (errno != 0) != fails {
			t.Errorf("a write failed %t: once that answer told the kernel the size: answered %d", fails, errno)
		}
	}
	for _, cuts := range []bool{false, true} {
		h, ino, fh := sharedLog(t, Config{}, false)
		at := uint64(2 * pieceLen)
		if cuts {
			at = pieceLen
			if errno, _ := h.cut(ino, fh, at, CallTruncate); errno != 0 {
				t.Fatalf("ftruncate answered %d", errno)
			}
		}
		h.ok(h.send(directAt(ino, fh, at)))
		h.ok(h.send(directAt(ino, fh, at+pieceLen)))
		if errno, size := h.cut(ino, fh, at+8, CallUnknown); errno != 0 || size != at+8 {
			t.Errorf("after its own cut %t: answered %d, size %d, want %d", cuts, errno, size, at+8)
		}
	}
}

// The kernel does not know where the mount put an append, so a truncate that may be its own and names
// the end it believes in fails rather than cut that append.
func TestATruncateOfAnUntoldCallerKeepsAMovedAppend(t *testing.T) {
	h, ino, fh := sharedLog(t, Config{}, true)
	if errno, _ := h.cutAlone(ino, fh, 2*pieceLen); errno != int32(EIO) {
		t.Errorf("answered %d", errno)
	}
	h.wantLog("a moved append", ino, fh, 3*pieceLen)
}

// The kernel can drop the answer that told it a size, so a truncate of an untold caller fails once
// after a direct write of the file failed, and as one resent after a restart, though a stat told
// the kernel: it may be the one that undoes that write. Asked again, it cuts.
func TestATruncateOfAnUntoldCallerThatMayUndoAWriteFailsOnce(t *testing.T) {
	for _, restarts := range []bool{false, true} {
		h, ino, fh := sharedLog(t, Config{}, false)
		h.ok(h.send(directAt(ino, fh, 0)))
		if restarts {
			h.successor(h.m.Handles(nil), h.m.Locks(nil))
			h.ok(h.send(directAt(ino, fh, 0)))
		}
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}))
		if !restarts {
			h.failDirect(pieces(ino, fh, pieceLen, words(3, 0, pieceLen)), 0, 1)
		}
		h.call = CallUnknown
		r := fuseproto.Request{Unique: h.unique + 2, Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: handleSize, Fh: fh, Size: pieceLen}}
		send := h.send
		if restarts {
			send = h.resend
			defer func() { h.unique += 2 }()
		}
		if errno, _ := h.reply(send(r)); errno != int32(EIO) {
			t.Errorf("restart %t: a truncate that may be the kernel's answered %d", restarts, errno)
		}
		if errno, size := h.cut(ino, fh, pieceLen, CallUnknown); errno != 0 || size != pieceLen {
			t.Errorf("restart %t: asked again, answered %d, size %d", restarts, errno, size)
		}
	}
}

// The first call through a file opened with O_DIRECT can be one the kernel fails by itself.
func TestATruncateOfAnUntoldCallerWithNoWriteBeforeItFails(t *testing.T) {
	h, ino, _ := sharedLog(t, Config{}, false)
	o, err := fuseproto.DecodeOpen(h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: ino, Flags: 2 | openDirect})))
	if err != nil {
		t.Fatal(err)
	}
	if errno, _ := h.cutAlone(ino, o.Fh, pieceLen); errno != int32(EIO) {
		t.Errorf("answered %d", errno)
	}
}

// An append put back in its place after a restart counts among those acknowledged before the call the
// kernel undoes.
func TestTheKernelsUndoingKeepsAnAppendCutByARestart(t *testing.T) {
	h, ino, fh := sharedLog(t, Config{}, false)
	r := pieces(ino, fh, pieceLen, words(2, 0, pieceLen))[0]
	h.held = true
	r.Unique = h.send(r)
	for len(h.reads) > 0 {
		rd := h.reads[0]
		h.reads = h.reads[1:]
		h.answerRead(rd)
		h.serve()
	}
	h.chunks, h.held = nil, false
	h.successor(h.m.Handles(nil), h.m.Locks(nil))
	h.ok(h.resend(r))
	if errno, _ := h.cut(ino, fh, 2*pieceLen, CallWrite); errno != 0 {
		t.Errorf("the kernel's truncate answered %d", errno)
	}
	h.wantLog("after a restart", ino, fh, 3*pieceLen)
}

// Once the node itself cut what another committed, the kernel's undoing takes the failed call's bytes
// from there on.
func TestTheKernelsUndoingAfterTheNodesOwnTruncateLeavesNothingOfTheCall(t *testing.T) {
	h, ino, fh := sharedLog(t, Config{}, false)
	if errno, size := h.cut(ino, fh, pieceLen, CallTruncate); errno != 0 || size != pieceLen {
		t.Fatalf("ftruncate answered %d, size %d", errno, size)
	}
	h.failDirect(pieces(ino, fh, pieceLen, words(3, 0, 2*pieceLen)), 1, 2)
	if errno, size := h.cut(ino, fh, pieceLen, CallWrite); errno != 0 || size != pieceLen {
		t.Errorf("answered %d, size %d, want %d", errno, size, pieceLen)
	}
}

// Another node extends the file between the node's own truncate at the owner and its late answer, the
// node having fetched that size: the kernel's undoing after it cuts none of the other node's.
func TestAnOwnTruncateAnsweredLateKeepsWhatAnotherNodeCommittedSince(t *testing.T) {
	h, ino, fh := sharedLog(t, Config{}, false)
	b := otherNode(h)
	b.unique += 100
	bfh := b.open(ino).Fh
	h.held = true
	h.call = CallTruncate
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: handleSize, Fh: fh, Size: pieceLen}})
	var late TxnSend
	var r meta.Result
	for i := 0; i < 50 && late.Txn == nil; i++ {
		switch {
		case len(h.openers) > 0:
			p := h.openers[0]
			h.openers = h.openers[1:]
			h.m.OpenerDone(&h.ctx, p.Token, &Creds{Call: CallTruncate}, &h.out)
		case len(h.reads) > 0:
			rd := h.reads[0]
			h.reads = h.reads[1:]
			h.answerRead(rd)
		case len(h.sent) > 0:
			late = h.sent[0]
			h.sent = h.sent[1:]
			r = h.apply(late.Txn)
		}
		h.serve()
	}
	if late.Txn == nil {
		t.Fatal("no truncate sent")
	}
	h.punch(ino, h.m.key(nil, ino, meta.SlotPurge, nil))
	b.ok(b.write(ino, bfh, pieceLen, words(8, 0, 2*pieceLen)))
	b.ok(b.datasync(ino, bfh))
	h.held = false
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}))
	h.m.TxnDone(&h.ctx, late.Token, &r, nil, &h.out)
	h.serve()
	h.ok(u)
	if errno, size := h.cut(ino, fh, pieceLen, CallWrite); errno != 0 || size != 3*pieceLen || !bytes.Equal(h.data[ino][pieceLen:3*pieceLen], words(8, 0, 2*pieceLen)) {
		t.Errorf("the kernel's undoing answered %d and left %d bytes, want the other node's %d", errno, size, 3*pieceLen)
	}
}

// cutAlone is cut by an untold caller, with no stat after it.
func (h *mount) cutAlone(ino, fh, size uint64) (int32, []byte) {
	h.call = CallUnknown
	return h.reply(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: handleSize, Fh: fh, Size: size}}))
}

// The kernel undoes a failed call of an io_uring through a handle the daemon opened for direct I/O too, with O_DIRECT
// or without (fuse_direct_write_iter, Linux 6.13), and its caller can't be told. A synced WRITE past the end that
// reports a loss is such a call: the truncate after it takes neither what another node fsynced past the size this
// kernel holds nor the WRITE's own bytes, which are stored, and neither does one that failed for want of space.
func TestAFailedRingWriteThroughADirectHandleCutsNothingAcknowledged(t *testing.T) {
	for name, flags := range map[string]uint32{"O_DSYNC": 0, "O_DSYNC and O_DIRECT": direct} {
		for _, shared := range []bool{false, true} {
			h, ino, _ := losing(t)
			h.ctx.Now = 1
			h.crash()
			o := h.openAs(ino, rdwr|openDsync|flags)
			if o.Flags&fuseproto.OpenDirectIO == 0 {
				t.Fatal("setup: the handle is not direct")
			}
			off, want := uint64(3), uint64(9)
			if shared {
				b := otherNode(h)
				bfh := b.open(ino).Fh
				b.ok(b.write(ino, bfh, 2*pieceLen, words(9, 0, pieceLen)))
				b.ok(b.datasync(ino, bfh))
				off, want = pieceLen, 3*pieceLen
			}
			h.errno(h.syncedAt(ino, o.Fh, off, []byte("record"), flags), EIO)
			errno, size := h.cut(ino, o.Fh, 3, CallUnknown)
			if size != want || !bytes.Equal(h.data[ino][off:off+6], []byte("record")) || shared && !bytes.Equal(h.data[ino][2*pieceLen:want], words(9, 0, pieceLen)) {
				t.Errorf("%s, another node's bytes past the end %t: the kernel's truncate answered %d and left %d bytes, want %d", name, shared, errno, size, want)
			}
		}
	}

	h, ino, fh := sharedLog(t, Config{}, false)
	h.m.handles[fh].direct = true
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}))
	w := directAt(ino, fh, 2*pieceLen)
	w.Flags &^= openDirect
	h.failDirect([]fuseproto.Request{w}, 0, 1)
	if errno, size := h.cut(ino, fh, pieceLen, CallUnknown); size != 2*pieceLen {
		t.Errorf("a plain WRITE failed: the kernel's truncate answered %d and left %d bytes, want %d", errno, size, 2*pieceLen)
	}
}
