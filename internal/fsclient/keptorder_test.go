package fsclient

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

func (a *area) want(name, want string, f func()) {
	a.t.Helper()
	if got := a.steps(f); got != want {
		a.t.Errorf("%s:\n got %s\nwant %s", name, got, want)
	}
}

// Each step of a write, a flush and a commit is a store the next one relies on
// (docs/design/kept-buffers.md, "The order of writes"): the bytes, the entry, the answer; a larger buffer's
// entry before the old one is freed; the entry's bytes until the flush is answered and its end until the commit is.
func TestTheOrderOfABufferedWritesStores(t *testing.T) {
	h, a := keptMount(t, 64, 16)
	ino, fh := h.create(meta.RootInode, "f")
	want := pattern(5200)
	put := func(off, n int) func() {
		return func() { h.write(ino, fh, uint64(off), want[off:off+n]) }
	}
	set := 0
	a.onSet = func(e *Entry) {
		if s := e.Spans[0]; e.Holds() {
			set++
			if got := a.Bytes(s.Buf)[s.Base-s.At : s.Hi-s.At]; !bytes.Equal(got, want[s.Base:s.Hi]) {
				t.Errorf("the entry of [%d, %d) is set before its bytes are in place", s.Base, s.Hi)
			}
		}
	}
	a.want("a write", "entry [0,100) end 100, answer", put(0, 100))
	a.want("one that joins it", "entry [0,200) end 200, answer", put(100, 100))
	a.want("one over it", "answer", put(10, 20))
	a.want("one that grows the buffer", "entry [0,200) end 200, free, entry [0,5200) end 5200, answer", put(200, 5000))
	a.want("an fsync", "flush [0,5200), entry end 5200, free, txn, clear, answer", func() { h.sync(fuseproto.OpFsync, ino, fh) })
	a.want("a write inside the size", "entry [0,100) end 100, answer", put(0, 100))
	a.want("one apart from it", "flush [0,100), clear, free, entry [4000,4100) end 4100, answer", put(4000, 100))
	a.want("an fsync of it", "flush [4000,4100), clear, free, txn, answer", func() { h.sync(fuseproto.OpFsync, ino, fh) })
	h.m.cfg.WriteBack = 0
	a.want("a write sent through past the size", "write [5200,5300), entry end 5300, answer", func() { h.write(ino, fh, 5200, pattern(100)) })
	a.want("one sent through inside it", "write [0,100), answer", func() { h.write(ino, fh, 0, pattern(100)) })
	a.want("an fsync of both", "txn, clear, answer", func() { h.sync(fuseproto.OpFsync, ino, fh) })
	if set != 6 {
		t.Errorf("%d entries of bytes were checked", set)
	}
}

// The entry lets go of flushed bytes, and of a size once it is committed or cut, before anything that counts on
// the flush: whatever another node, or a next write of this one, then does to the file, a successor finds no older
// bytes to write over it.
func TestAnEntryIsGoneBeforeAnythingCountsOnItsFlush(t *testing.T) {
	setattr := func(ino, size uint64) fuseproto.Request {
		return fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: size}}
	}
	for _, tc := range []struct {
		name, want string
		f          func(h *mount, ino, fh, g, gh uint64)
	}{
		{"the next write, sent through", "flush [100,200), entry end 200, free, write [150,8150), entry end 8150, answer", func(h *mount, ino, fh, _, _ uint64) {
			h.m.cfg.WriteBack = 0
			h.write(ino, fh, 150, pattern(8000))
		}},
		{"an unlock", "flush [100,200), entry end 200, free, txn, clear, txn, answer", func(h *mount, ino, fh, _, _ uint64) {
			h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false))
		}},
		{"a drain that cuts", "flush [100,200), entry end 200, free, clear, drained", func(h *mount, ino, _, _, _ uint64) {
			ask := h.ask(ino)
			ask.Cuts, ask.Ctime = true, h.m.nodes[ino].wctime+1
			h.m.Drain(&h.ctx, ask, &h.out)
			h.serve()
		}},
		{"a drain that cuts nothing", "flush [100,200), entry end 200, free, drained", func(h *mount, ino, _, _, _ uint64) {
			ask := h.ask(ino)
			ask.Cuts, ask.Ctime = true, h.m.nodes[ino].wctime
			h.m.Drain(&h.ctx, ask, &h.out)
			h.serve()
		}},
		{"a close, which unlocks", "answer, flush [100,200), entry end 200, free, txn, clear, txn, closed", func(h *mount, ino, fh, _, _ uint64) { h.release(ino, fh) }},
		{"a punch", "flush [100,200), entry end 200, free, punch, txn, answer", func(h *mount, ino, fh, _, _ uint64) {
			h.fallocate(ino, fh, 0, 50, fuseproto.FallocPunchHole|fuseproto.FallocKeepSize)
		}},
		{"the node's own truncate", "flush [100,200), entry end 200, free, txn, clear, answer", func(h *mount, ino, _, _, _ uint64) { h.send(setattr(ino, 4)) }},
		{"one inside what it wrote", "flush [100,200), entry end 200, free, txn, clear, answer", func(h *mount, ino, _, _, _ uint64) { h.send(setattr(ino, 150)) }},
		{"a copy into the file", "read, flush [100,200), entry end 200, free, read, entry [5000,5100) end 5100, answer", func(h *mount, ino, fh, g, gh uint64) {
			h.send(fuseproto.Request{Opcode: fuseproto.OpCopyFileRange, NodeID: g, Fh: gh, OutNodeID: ino, OutFh: fh, OutOffset: 5000, Length: 100})
		}},
		{"a read", "flush [100,200), entry end 200, free, read, answer", func(h *mount, ino, fh, _, _ uint64) { h.read(ino, fh, 0, 200) }},
		{"the undoing of a failed direct write", "flush [100,200), entry end 200, free, entry end 150, answer", func(h *mount, ino, fh, _, _ uint64) {
			h.cut(ino, fh, 150, CallWrite)
		}},
		{"an unlock whose commit fails", "flush [100,200), entry end 200, free, txn, state, clear, txn, answer", func(h *mount, ino, fh, _, _ uint64) {
			h.held = true
			h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false))
			c := h.chunks[0]
			h.chunks = nil
			h.answerChunk(c)
			h.serve()
			h.held = false
			h.m.TxnDone(&h.ctx, h.sent[0].Token, nil, &core.PoolExhaustedError{Requested: 246}, &h.out)
			h.sent = nil
			h.serve()
		}},
	} {
		h, a := keptMount(t, 64, 16)
		g, gh := h.create(meta.RootInode, "g")
		h.ok(h.write(g, gh, 0, pattern(100)))
		h.ok(h.sync(fuseproto.OpFsync, g, gh))
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
		h.ok(h.write(ino, fh, 0, pattern(100)))
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		h.ok(h.write(ino, fh, 100, pattern(100)))
		a.want(tc.name, tc.want, func() { tc.f(h, ino, fh, g, gh) })
	}
}

// A write the disks refuse, a release's commit that failed and a session left each lose what the file's entry
// holds: the state written before the entry goes names the loss of every handle, and the write that waited behind the
// flush is buffered only after it.
func TestTheStateTellsOfALossBeforeItsEntryGoes(t *testing.T) {
	const kept = "entry [32,48) end 48, "
	for _, tc := range []struct {
		name, want string
		fenced     bool
		f          func(h *mount, ino, fh uint64)
	}{
		{"a refused flush", "flush [0,16), state, clear, free, " + kept + "answer", false, func(h *mount, ino, fh uint64) {
			h.held = true
			h.write(ino, fh, 32, pattern(16))
			c := h.chunks[0]
			h.chunks = nil
			h.m.ChunkDone(&h.ctx, &chunkstore.Completion{Token: c.Token, Off: c.Off, Status: chunkstore.StatusNoSpace, Buf: core.NoBuf}, &h.out)
			h.serve()
		}},
		{"a session left", "state, clear, free", true, func(h *mount, _, _ uint64) { h.m.SetSession(8, &h.out); h.serve() }},
		{"one left with the flush in flight", "flush [0,16), state, clear, free, answer 5", true, func(h *mount, ino, fh uint64) {
			h.held = true
			h.sync(fuseproto.OpFsync, ino, fh)
			h.m.SetSession(8, &h.out)
			h.serve()
			c := h.chunks[0]
			h.chunks = nil
			h.answerChunk(c)
			h.serve()
		}},
	} {
		h, a := keptMount(t, 64, 16)
		ino, fh := h.create(meta.RootInode, "f")
		other := h.openAs(ino, rdwr).Fh
		h.ok(h.write(ino, fh, 0, pattern(64)))
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		h.ok(h.write(ino, fh, 0, pattern(16)))
		h.settleReads()
		a.want(tc.name, tc.want, func() { tc.f(h, ino, fh) })
		if len(a.told) != 1 || len(a.told[0]) != 2 {
			t.Fatalf("%s: states %+v", tc.name, a.told)
		}
		for _, hd := range a.told[0] {
			if hd.Fh != fh && hd.Fh != other || hd.Fenced != tc.fenced || !tc.fenced && !(hd.Lost && hd.Untold) {
				t.Errorf("%s: the state written first names handle %+v", tc.name, hd)
			}
		}
		if !a.unreported {
			t.Errorf("%s: the state written first names no loss of the file", tc.name)
		}
	}
}

// A file past the index's bound is buffered all the same, and the state its answer waits for says that nothing keeps its
// writes; its next write takes the place another file's entry gives back, and the state says so.
func TestAFilePastTheIndexIsNotKept(t *testing.T) {
	h, a := keptMount(t, 64, 1)
	f, fh := h.create(meta.RootInode, "f")
	g, gh := h.create(meta.RootInode, "g")
	unkept := func() (fs []uint64) {
		for _, hd := range h.m.Handles(nil) {
			if hd.Unkept {
				fs = append(fs, hd.Ino)
			}
		}
		return fs
	}
	h.ok(h.write(f, fh, 0, pattern(100)))
	h.m.changed = false
	a.want("a write past the bound", "full, answer", func() { h.write(g, gh, 0, pattern(100)) })
	if got := unkept(); !slices.Equal(got, []uint64{g}) || !h.m.changed {
		t.Fatalf("the state names %#x as not kept, and is to be written: %t", got, h.m.changed)
	}
	h.ok(h.sync(fuseproto.OpFsync, f, fh))
	h.m.changed = false
	a.want("its next write", "entry [0,200) end 200, answer", func() { h.write(g, gh, 100, pattern(100)) })
	if got := unkept(); got != nil || !h.m.changed {
		t.Fatalf("the state still names %#x as not kept, or is not to be written: %t", got, h.m.changed)
	}
	h.ok(h.write(f, fh, 100, pattern(100)))
	h.ok(h.sync(fuseproto.OpFsync, f, fh))
	if got := unkept(); got != nil {
		t.Fatalf("a file that owes nothing is named as not kept: %#x", got)
	}
}

// An append placed past the kernel's own offset leaves how far in the entry, by which a successor tells it from
// the bytes of a failed direct write.
func TestAnEntryHoldsHowFarAnAppendWasMoved(t *testing.T) {
	a := newArea(t, 16<<20, 16)
	h, ino, _ := sharedLog(t, Config{Grants: granted(0, 64), WriteBack: 1 << 20, Kept: a}, true)
	if e := a.entries[h.m.nodes[ino].entry.Index]; e.Shift != pieceLen || e.Spans[0].Base != 2*pieceLen || e.End != 3*pieceLen {
		t.Fatalf("the entry of an append moved by %d bytes to %d is %+v", pieceLen, 2*pieceLen, e)
	}
}

// The state lists an append before its entry counts its bytes wherever a successor could place the resent one
// elsewhere: under a lock of the file, beside a lock request in hand, whose key may be there by then, and beside a change
// no state has yet. One at the kernel's own offset costs no state write, nor one the state lists already. Planted
// listedLate, the entry comes first.
func TestTheStateListsAnAppendBeforeItsEntry(t *testing.T) {
	for _, tc := range []struct {
		name   string
		listed bool
		before func(h *mount, ino, fh uint64)
	}{
		{"under a lock", true, func(h *mount, ino, fh uint64) {
			h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
		}},
		{"beside a lock request", true, func(h *mount, ino, fh uint64) {
			h.held = true
			h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false))
		}},
		{"beside a change to write", true, nil},
		{"under no lock", false, func(*mount, uint64, uint64) {}},
	} {
		for _, late := range []bool{false, true} {
			h, a := keptMount(t, 64, 16)
			h.m.plant.listedLate = late
			ino, fh := h.create(meta.RootInode, "log")
			h.ok(h.write(ino, fh, 0, pattern(100)))
			h.ok(h.sync(fuseproto.OpFsync, ino, fh))
			if tc.before != nil {
				tc.before(h, ino, fh)
			}
			h.m.changed = tc.before == nil
			var u uint64
			got := a.steps(func() {
				u = h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Offset: 100, Size: 4, Data: []byte("bbbb"), Flags: openAppend})
			})
			if want := tc.listed && !late; strings.HasPrefix(got, "state, entry [100,104) end 104") != want || !want && !strings.HasPrefix(got, "entry [100,104) end 104") {
				t.Errorf("%s, late %t: %s", tc.name, late, got)
			} else if want && !slices.Equal(a.appends[0], []Append{{Unique: u, Offset: 100}}) {
				t.Errorf("%s: the state lists %+v", tc.name, a.appends)
			}
		}
	}
}
