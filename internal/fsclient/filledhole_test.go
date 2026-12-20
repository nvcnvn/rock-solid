package fsclient

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// filledHole makes file name with chunks 0, 2 and then 1 written, so its hole was filled.
func filledHole(h *mount, name string) (uint64, uint64) {
	ino, fh := h.create(meta.RootInode, name)
	h.ok(h.write(ino, fh, 0, make([]byte, 100)))
	h.ok(h.write(ino, fh, 2*core.ChunkSize, []byte("far")))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.ok(h.write(ino, fh, 1*core.ChunkSize, []byte("fill")))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	return ino, fh
}

// appendTxns is the Txns n sequential whole-chunk appends from chunk first send.
func appendTxns(h *mount, ino, fh, first, n uint64) int {
	before := len(h.txns)
	for c := first; c < first+n; c++ {
		h.ok(h.write(ino, fh, c*core.ChunkSize, make([]byte, 4096)))
	}
	return len(h.txns) - before
}

// Sequential appends to a file whose hole was filled raise alloc_end in the doubling steps an
// append to any other file takes, not one chunk per raise.
func TestAppendsAfterAFilledHoleKeepTheirRaiseSteps(t *testing.T) {
	h := newMount(t, Config{})
	pino, pfh := h.create(meta.RootInode, "plain")
	h.ok(h.write(pino, pfh, 0, make([]byte, 100)))
	h.ok(h.write(pino, pfh, 1*core.ChunkSize, make([]byte, 100)))
	h.ok(h.write(pino, pfh, 2*core.ChunkSize, make([]byte, 100)))
	h.ok(h.sync(fuseproto.OpFsync, pino, pfh))
	plain := appendTxns(h, pino, pfh, 3, 24)
	ino, fh := filledHole(h, "filled")
	filled := appendTxns(h, ino, fh, 3, 24)
	if filled > plain+2 {
		t.Fatalf("24 appends after a filled hole sent %d Txns, after no hole %d: attrs %+v", filled, plain, h.attr(ino))
	}
}

// A punch sends no partial punch to a chunk the attributes do not hold: a tombstoned chunk there
// gets a zero block that no purge, which skips the hole, frees (TestAPunchSendsNothingPastAllocEnd).
func TestAPunchSendsNothingIntoTheHoleAFilledHoleLeaves(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := filledHole(h, "f")
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 4 * core.ChunkSize}}))
	a := h.attr(ino)
	h.held = true
	h.fallocate(ino, fh, 3*core.ChunkSize+100, 100, fuseproto.FallocPunchHole|fuseproto.FallocKeepSize)
	assertNoPartialPunchOutside(t, h, a)
}

// A punch that starts in, covers, ends in, ends at, starts at or lies inside the hole between a
// file's data zeroes its range and sends no partial punch to a chunk of the hole.
func TestAPunchAroundAMiddleHoleSendsNothingIntoIt(t *testing.T) {
	const c = core.ChunkSize
	for _, tc := range []struct {
		name   string
		off, n uint64
	}{
		{"starts in the hole", c + 100, c + 400},
		{"covers the hole", 100, 2*c + 400},
		{"ends in the hole", 500, c - 300},
		{"ends at the hole's end", 500, 2*c - 500},
		{"starts at the hole's end", 2 * c, 300},
		{"inside the hole", c + 10, 100},
	} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, pattern(int(c))))
		h.ok(h.write(ino, fh, 2*c, pattern(int(c))))
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		a := h.attr(ino)
		if a.HoleLo != 1 || a.HoleHi != 2 {
			t.Fatalf("%s: want the hole at chunk 1: %+v", tc.name, a)
		}
		h.held = true
		u := h.fallocate(ino, fh, tc.off, tc.n, fuseproto.FallocPunchHole|fuseproto.FallocKeepSize)
		for _, cc := range drainHeld(h) {
			for _, e := range []uint64{cc.Off, cc.Off + cc.Punch - 1} {
				if cc.Punch != 0 && !a.Holds(e/c, e/c) && e%c != 0 && e%c != c-1 {
					t.Errorf("%s: a punch sent [%d, +%d), partly into chunk %d of the hole", tc.name, cc.Off, cc.Punch, e/c)
				}
			}
		}
		h.held = false
		h.ok(u)
		want := append(append(pattern(int(c)), make([]byte, c)...), pattern(int(c))...)
		clear(want[tc.off:min(tc.off+tc.n, 3*c)])
		if got := h.read(ino, fh, 0, uint32(3*c)); !bytes.Equal(got, want) {
			t.Errorf("%s: the file does not read as its data with the range zeroed", tc.name)
		}
	}
}

// lseek takes a hole that ends the allocation, as a filled hole leaves, as no data: SEEK_HOLE
// answers its start, and SEEK_DATA from there finds none.
func TestSeekTakesTheHoleAFilledHoleLeavesAsAHole(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := filledHole(h, "f")
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 8 * core.ChunkSize}}))
	a := h.attr(ino)
	if a.End() >= a.AllocEnd {
		t.Fatalf("no hole ends the allocation: %+v", a)
	}
	end := a.End() * core.ChunkSize
	seek := func(off uint64, whence uint32) uint64 {
		return h.send(fuseproto.Request{Opcode: fuseproto.OpLseek, NodeID: ino, Fh: fh, Offset: off, OpFlags: whence})
	}
	if b := h.ok(seek(0, fuseproto.SeekHole)); len(b) != 8 || binary.LittleEndian.Uint64(b) != end {
		t.Errorf("lseek(0, SEEK_HOLE) answered %x, want %d: %+v", b, end, a)
	}
	h.errno(seek(end, fuseproto.SeekData), ENXIO)
}

// drainHeld answers every call h holds until it holds none, and returns the chunk calls among them.
func drainHeld(h *mount) (all []ChunkCall) {
	for len(h.reads)+len(h.sent)+len(h.chunks) > 0 {
		rds, ss, cs := h.reads, h.sent, h.chunks
		h.reads, h.sent, h.chunks = nil, nil, nil
		all = append(all, cs...)
		for _, rd := range rds {
			h.answerRead(rd)
		}
		for _, s := range ss {
			h.answerTxn(s)
		}
		for _, c := range cs {
			h.answerChunk(c)
		}
		h.serve()
	}
	return all
}

func assertNoPartialPunchOutside(t *testing.T, h *mount, a meta.Attr) {
	t.Helper()
	cs := drainHeld(h)
	if len(cs) == 0 {
		t.Logf("no chunk call at all")
	}
	for _, c := range cs {
		if c.Punch == 0 {
			continue
		}
		for _, edge := range []uint64{c.Off, c.Off + c.Punch - 1} {
			if ch := edge / core.ChunkSize; !a.Holds(ch, ch) {
				t.Fatalf("a punch sent [%d, +%d) partly into chunk %d, which %+v does not hold: its zero block leaks", c.Off, c.Punch, ch, a)
			}
		}
	}
}
