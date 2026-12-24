package fsclient

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// keptSuccessor replaces h's machine as a crash and an adoption do, and, with keep, gives the
// successor what docs/design/kept-buffers.md has an index entry hold of ino: the buffered bytes, the end of
// the writes no commit carried, the ctime of the furthest and how far the last append was moved.
func (h *mount) keptSuccessor(ino uint64, keep bool) {
	h.t.Helper()
	old := h.m
	hs, ls := old.Handles(nil), old.Locks(nil)
	n := old.nodes[ino]
	if keep {
		for i := range hs {
			hs[i].Lost, hs[i].Wrote = false, true
		}
	}
	h.successor(hs, ls)
	if keep {
		s := h.m.node(ino)
		s.wb, s.written, s.wctime, s.wrote, s.lastWrite, s.writes, s.shift = n.wb, n.written, n.wctime, n.wrote, n.lastWrite, n.writes, n.shift
		h.m.wbBytes = old.wbBytes
	}
}

// An append under a lock is in the file once, though its daemon died between the entry that names its
// bytes and its answer, so that the kernel sends it again: state in, a synced file "aaaa" and an append of "bbbb"
// taken but not answered; state out, "aaaabbbb". With the first copy dropped, as a crash does today, it lands at the end
// again. With the first copy kept, the end counts it already, and only the state's list of the appends in hand says
// where it goes: also when a first successor flushed and committed that copy and died in turn, the append still
// unanswered. A state written only once the entry is set may not list it, which twice names the outcome of.
func TestAnAppendResentToAKeptBuffersSuccessor(t *testing.T) {
	const once, twice = "aaaabbbb", "aaaabbbbbbbb"
	for _, tc := range []struct {
		name                    string
		keep, listed, committed bool
		want                    string
	}{
		{"the first copy dropped", false, true, false, once},
		{"the first copy kept", true, true, false, once},
		{"the first copy kept, flushed and committed before a second crash", true, true, true, once},
		{"the first copy kept, the append in no state", true, false, false, twice},
	} {
		h := newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
		ino, fh := h.create(meta.RootInode, "log")
		h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Size: 4, Data: []byte("aaaa"), Flags: openAppend}))
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: fh}))
		w := fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Offset: 4, Size: 4, Data: []byte("bbbb"), Flags: openAppend}
		u := h.send(w)
		if tc.keep && h.m.nodes[ino].wb.buf == core.NoBuf {
			t.Fatal("the append was not buffered")
		}
		if !tc.listed {
			h.m.appends = nil
		}
		h.keptSuccessor(ino, tc.keep)
		if tc.committed {
			h.ok(h.sync(fuseproto.OpFsync, ino, fh))
			if a := h.attr(ino); a.Size != 8 {
				t.Fatalf("the successor committed %d bytes, want 8", a.Size)
			}
			h.keptSuccessor(ino, true)
		}
		w.Unique = u | fuseproto.UniqueResend
		h.m.Request(&h.ctx, h.now, &w, &h.out)
		h.serve()
		h.ok(w.Unique)
		h.sync(fuseproto.OpFsync, ino, fh) // without the first copy kept it fails, the loss's report
		if got := string(h.data[ino][:h.attr(ino).Size]); got != tc.want {
			t.Errorf("%s: after the append was sent again the file holds %q, want %q", tc.name, got, tc.want)
		}
	}
}

// The kernel undoes a failed direct call by a truncate to the size it holds, which knows nothing of how far past
// its own offset the daemon placed an append. State in, a page of this node's, one of another node's and an
// append placed after both, answered and kept, then a crash and the undoing of a direct call that sent no WRITE; state
// out, all three pages. A successor not told the shift takes the append for the failed call's, and nobody hears of it.
func TestAKeptAppendOutlivesTheUndoingOfAFailedDirectCall(t *testing.T) {
	for told, want := range map[bool]uint64{true: 3 * pieceLen, false: 2 * pieceLen} {
		h, ino, fh := sharedLog(t, Config{Grants: granted(0, 64), WriteBack: 1 << 20}, true)
		n := h.m.nodes[ino]
		if n.wb.buf == core.NoBuf || n.shift != pieceLen {
			t.Fatalf("the append is not buffered, or its shift is %d", n.shift)
		}
		h.keptSuccessor(ino, true)
		if !told {
			h.m.nodes[ino].shift = 0
		}
		h.attr(ino)
		if errno, _ := h.cut(ino, fh, 2*pieceLen, CallWrite); errno != 0 {
			t.Fatalf("the undoing answered %d", errno)
		}
		h.ok(h.datasync(ino, fh))
		if a := h.attr(ino); a.Size != want {
			t.Errorf("shift told %t: the file is %d bytes, want %d", told, a.Size, want)
		}
	}
}

// A cut of the node's own whose answer the crash took holds, though the entry still names the end of the
// writes from before it: state in, 8 bytes written and a truncate to 4 stored but not answered; state out,
// 4 bytes, whether the kernel's resent truncate or another process's fsync reaches the successor first.
func TestATruncateResentToAKeptBuffersSuccessorHolds(t *testing.T) {
	for _, syncFirst := range []bool{false, true} {
		h := newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, []byte("aaaabbbb")))
		was := *h.m.nodes[ino]
		r := fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 4}}
		u := h.send(r)
		h.ok(u)
		n := h.m.nodes[ino]
		// The entry as the flush before the cut left it.
		n.wb, n.written, n.wctime, n.wrote, n.lastWrite, n.writes = wbuf{landed: 8}, was.written, was.wctime, true, was.lastWrite, was.writes
		h.keptSuccessor(ino, true)
		if syncFirst {
			h.m.Drain(&h.ctx, h.ask(ino), &h.out)
			h.serve()
			h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		}
		r.Unique = u | fuseproto.UniqueResend
		h.m.Request(&h.ctx, h.now, &r, &h.out)
		h.serve()
		h.ok(r.Unique)
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		if a := h.attr(ino); a.Size != 4 {
			t.Errorf("fsync first %v: the file is %d bytes after its cut to 4", syncFirst, a.Size)
		}
	}
}

// A file whose handle was never told of an old loss and that now has a kept write, and one that never lost any, both
// have every handle Lost and no file's loss unreported. So a successor that takes the write back clears
// Lost by each handle's Untold: the one that waits for its report, and no other.
func TestTheStateTellsAnUntoldHandleBesideAKeptWrite(t *testing.T) {
	state := func(lose bool) ([]Handle, []Unreported) {
		h := newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
		ino, a := h.create(meta.RootInode, "f")
		b := h.openAs(ino, rdwr).Fh
		h.ok(h.write(ino, a, 0, pattern(64)))
		if lose {
			h.held = true
			u := h.sync(fuseproto.OpFsync, ino, b)
			h.held = false
			h.flushRefused()
			h.errno(u, ENOSPC)
			if h.m.handles[a].lost == 0 {
				t.Fatal("the other handle has nothing left to be told")
			}
			h.ok(h.write(ino, b, 0, pattern(64)))
		} else {
			h.ok(h.sync(fuseproto.OpFsync, ino, b))
			h.ok(h.write(ino, b, 64, pattern(64)))
		}
		hs := unopened(h.m.Handles(nil))
		for i := range hs {
			hs[i].Failed = 0 // the FSYNC that did report the loss, which says nothing of the other handle
		}
		return hs, h.m.Unreported(nil)
	}
	hs, us := state(true)
	clean, none := state(false)
	if len(hs) != 2 || !hs[0].Untold || hs[1].Untold || clean[0].Untold || clean[1].Untold {
		t.Fatalf("the untold handle is not the one marked: %+v, and with no loss %+v", hs, clean)
	}
	hs[0].Untold = false
	if !slices.Equal(hs, clean) || !slices.Equal(us, none) {
		t.Fatalf("more than the mark tells them apart: %+v %+v and %+v %+v", hs, us, clean, none)
	}
}

// One call to the machine tells of a refused flush and buffers the write that waited behind it, before the
// daemon can write the state: an entry the machine set as it goes would replace the lost bytes' own while no state
// tells of the loss yet, and the buffer the flush gave back is free for any file.
func TestAWriteIsBufferedBeforeTheStateTellsOfARefusedFlush(t *testing.T) {
	h := newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(64)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.ok(h.write(ino, fh, 0, pattern(16)))
	h.held = true
	h.write(ino, fh, 32, pattern(16))
	h.settleReads()
	if len(h.chunks) != 1 {
		t.Fatalf("%d chunk calls, want the flush", len(h.chunks))
	}
	c := h.chunks[0]
	h.chunks, h.m.changed = nil, false
	h.m.ChunkDone(&h.ctx, &chunkstore.Completion{Token: c.Token, Off: c.Off, Status: chunkstore.StatusNoSpace, Buf: core.NoBuf}, &h.out)
	w := h.m.nodes[ino].wb
	if !h.m.changed || h.m.handles[fh].lost == 0 || w.base != 32 || w.hi != 48 {
		t.Fatalf("after the refusal: state to write %v, handle's loss %d, buffer from %d", h.m.changed, h.m.handles[fh].lost, w.base)
	}
}
