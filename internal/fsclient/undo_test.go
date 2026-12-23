package fsclient

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// failDirect sends rs, the WRITEs of one direct call, fails the i-th for want of space and answers
// the others.
func (h *mount) failDirect(rs []fuseproto.Request, i int) {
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
	c := h.chunks[i]
	h.chunks = slices.Delete(h.chunks, i, i+1)
	h.m.ChunkDone(&h.ctx, &chunkstore.Completion{Token: c.Token, Status: chunkstore.StatusNoSpace, Buf: core.NoBuf}, &h.out)
	h.serve()
	h.finishHeld(false)
	h.held = false
	h.errno(us[i], ENOSPC)
}

func (h *mount) cutThrough(ino, fh, size uint64) uint64 {
	h.t.Helper()
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize | fuseproto.AttrFh, Fh: fh, Size: size}}))
	h.punch(ino, h.m.key(nil, ino, meta.SlotPurge, nil))
	return h.attr(ino).Size
}

// The kernel undoes a direct call that failed past the size it holds by a truncate to that size,
// which another node's commit may have passed: what that node committed stays, whatever part
// failed, for an append under the lock, whose own bytes go, and for a write at an offset, where the
// truncate fails, as the kernel drops its answer. The next truncate through the handle, a program's,
// cuts all it asks for, after a restart too.
func TestAFailedDirectWriteCutsNothingAnotherNodeCommitted(t *testing.T) {
	for _, app := range []bool{true, false} {
		at, want := uint64(pieceLen), int32(0)
		if !app {
			at, want = 4*pieceLen, int32(EIO)
		}
		for i := range 6 {
			fails, restarts := i%3, i > 2
			h := newMount(t, Config{})
			ino, fh := h.create(meta.RootInode, "log")
			h.ok(h.write(ino, fh, 0, words(1, 0, pieceLen)))
			h.ok(h.datasync(ino, fh))
			b := otherNode(h)
			bfh := b.open(ino).Fh
			b.ok(b.write(ino, bfh, at, words(9, 0, pieceLen)))
			b.ok(b.datasync(ino, bfh))
			h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
			rs := pieces(ino, fh, pieceLen, words(2, 0, 3*pieceLen))
			if !app {
				for i := range rs {
					rs[i].Flags &^= openAppend
				}
			}
			h.m.changed = false
			h.failDirect(rs, fails)
			if restarts {
				hs := h.m.Handles(nil)
				if !h.m.changed || !hs[0].Undo {
					t.Fatalf("a failure to undo left the state %+v, to write %t", hs, h.m.changed)
				}
				h.successor(hs, h.m.Locks(nil))
				want = int32(EIO)
			}
			cut := func(size uint64) (int32, uint64) {
				u := h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize | fuseproto.AttrFh, Fh: fh, Size: size}})
				h.punch(ino, h.m.key(nil, ino, meta.SlotPurge, nil))
				errno, _ := h.reply(u)
				return errno, h.attr(ino).Size
			}
			if errno, size := cut(pieceLen); errno != want || size != at+pieceLen || !bytes.Equal(h.data[ino][at:size], words(9, 0, pieceLen)) {
				t.Errorf("append %t, part %d failed, restart %t: errno %d, size %d once undone, want %d, or bytes out of place", app, fails, restarts, errno, size, at+pieceLen)
			}
			if errno, size := cut(pieceLen / 2); errno != 0 || size != pieceLen/2 {
				t.Errorf("append %t, part %d failed, restart %t: a program's truncate to %d answered %d, size %d", app, fails, restarts, pieceLen/2, errno, size)
			}
		}
	}
}

// Two programs of a node append to a log by direct calls under its lock, through one handle or two,
// and the second's call fails: what the kernel then undoes is that call, not the first's append,
// which no commit covers yet, nor another node's.
func TestAFailedDirectAppendLeavesTheNodesOwnAppendBeforeIt(t *testing.T) {
	for _, handles := range []int{1, 2} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "log")
		h.ok(h.write(ino, fh, 0, words(1, 0, pieceLen)))
		h.ok(h.datasync(ino, fh))
		b := otherNode(h)
		bfh := b.open(ino).Fh
		b.ok(b.write(ino, bfh, pieceLen, words(9, 0, pieceLen)))
		b.ok(b.datasync(ino, bfh))
		h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
		fh2 := fh
		if handles == 2 {
			fh2 = h.open(ino).Fh
		}
		h.ok(h.send(pieces(ino, fh, pieceLen, words(2, 0, pieceLen))[0]))
		h.failDirect(pieces(ino, fh2, 2*pieceLen, words(3, 0, 2*pieceLen)), 1)
		if size := h.cutThrough(ino, fh2, 2*pieceLen); size != 3*pieceLen {
			t.Fatalf("%d handles: size %d once undone, want %d", handles, size, 3*pieceLen)
		}
		if d := h.data[ino]; !bytes.Equal(d[pieceLen:2*pieceLen], words(9, 0, pieceLen)) || !bytes.Equal(d[2*pieceLen:3*pieceLen], words(2, 0, pieceLen)) {
			t.Errorf("%d handles: bytes out of place", handles)
		}
	}
}

// A failed direct write whose truncate the kernel did not send is over once an fsync or the next
// write call arrives, so a program's ftruncate after it cuts all it asks for; a later WRITE of the
// same call, and one resent, leave it standing.
func TestAFailedDirectWriteIsOverAtTheNextCall(t *testing.T) {
	for _, tc := range []struct {
		name  string
		send  func(h *mount, ino, fh uint64)
		stays bool
	}{
		{"fsync", func(h *mount, ino, fh uint64) { h.datasync(ino, fh) }, false},
		{"the write again", func(h *mount, ino, fh uint64) { h.send(directAt(ino, fh, pieceLen)) }, false},
		{"a later write without O_DIRECT", func(h *mount, ino, fh uint64) { h.write(ino, fh, 3*pieceLen, words(6, 3*pieceLen, 64)) }, false},
		{"a page written back", func(h *mount, ino, fh uint64) {
			h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Size: 64, Data: words(6, 0, 64), OpFlags: fuseproto.WriteCache})
		}, true},
		{"a later part", func(h *mount, ino, fh uint64) { h.send(directAt(ino, fh, 2*pieceLen)) }, true},
		{"a part resent", func(h *mount, ino, fh uint64) {
			r := directAt(ino, fh, 0)
			r.Unique = 1<<20 | fuseproto.UniqueResend
			h.m.Request(&h.ctx, h.now, &r, &h.out)
			h.serve()
		}, true},
	} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, words(1, 0, 4*pieceLen)))
		h.ok(h.datasync(ino, fh))
		h.failDirect([]fuseproto.Request{directAt(ino, fh, pieceLen)}, 0)
		tc.send(h, ino, fh)
		if got := h.m.Handles(nil)[0].Undo; got != tc.stays {
			t.Errorf("after %s, a write left to undo: %t, want %t", tc.name, got, tc.stays)
		}
	}
}

func directAt(ino, fh, off uint64) fuseproto.Request {
	r := pieces(ino, fh, off, words(5, int64(off), pieceLen))[0]
	r.Flags &^= openAppend
	return r
}
