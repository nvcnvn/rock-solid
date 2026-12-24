package fsclient

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// cutAtItsLook has a client leave 4096 bytes past the end of a file and die, and call look at them on h. Once that
// look read them, another node cuts the file to nothing, whose attributes the reads beside the look bring, and the
// purge of the cut runs. It returns once h has nothing left to do.
func cutAtItsLook(t *testing.T, call func(h *mount, ino, fh uint64) uint64) (h *mount, ino, fh, u uint64) {
	h, ino, fh = gapMount(t)
	h.deadWrite(ino, 8192)
	h.held, h.heldLooks = true, true
	u = call(h, ino, fh)
	for len(h.chunks) == 0 && h.step() {
	}
	if len(h.chunks) != 1 || !h.chunks[0].Read {
		t.Fatalf("the call past a gap sent %+v, want its look", h.chunks)
	}
	look := h.chunks[0]
	h.chunks = nil
	h.answerChunk(look)
	h.serve()
	other := otherNode(h)
	other.held, other.heldLooks = false, false
	other.resize(ino, 0)
	h.purgeNow(ino)
	h.held, h.heldLooks = false, false
	for h.step() {
	}
	return h, ino, fh, u
}

// gapCalls are calls past a gap, up to byte 16384 or writing only from there on.
var gapCalls = []struct {
	name string
	call func(h *mount, ino, fh uint64) uint64
}{
	{"a write", func(h *mount, ino, fh uint64) uint64 { return h.write(ino, fh, 16384, pattern(4096)) }},
	{"a truncate up", func(h *mount, ino, _ uint64) uint64 {
		return h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 16384}})
	}},
	{"an fallocate", func(h *mount, ino, fh uint64) uint64 { return h.fallocate(ino, fh, 0, 16384, 0) }},
}

// A call finds a dead client's bytes past the end of the file. Another node cuts the file to nothing and its purge
// runs before the call settles the file, so no chunk is left past the size. The call ends well over zeros, and the
// file can be cut, grown, synced and cut again after it: no purge entry stays that nobody can read (#501).
func TestAFileCutToNothingUnderALookIsNotStuck(t *testing.T) {
	for _, c := range gapCalls {
		t.Run(c.name, func(t *testing.T) {
			h, ino, fh, u := cutAtItsLook(t, c.call)
			key := h.m.key(nil, ino, meta.SlotPurge, nil)
			for _, kv := range h.scanNow(Read{Start: key, End: append(bytes.Clone(key), 0), Limit: 1}) {
				if p, err := meta.DecodePurge(kv.Value); err != nil {
					t.Fatalf("the file is left with the purge entry %x, which nobody can read", kv.Value)
				} else if p.Count() == 0 {
					t.Fatalf("the file is left with the purge entry %+v, which names no space", p)
				}
			}
			h.ok(u)
			h.ok(h.sync(fuseproto.OpFsync, ino, fh))
			h.allZero(t, ino, fh, 0, 16384, "a file cut to nothing and grown")
			h.resize(ino, 100)
			h.purgeNow(ino)
			h.ok(h.write(ino, fh, 8192, pattern(4096)))
			h.ok(h.sync(fuseproto.OpFsync, ino, fh))
			if got := h.read(ino, fh, 8192, 4096); !bytes.Equal(got, pattern(4096)) {
				t.Fatalf("a write after it reads as %d other bytes", len(got))
			}
			if got := h.attr(ino).Size; got != 12288 {
				t.Fatalf("the file is %d bytes long, want 12288", got)
			}
		})
	}
}

// A release before #501's fix left a file with a settle's entry that names no space. A truncate of the file goes
// through at once, and a write past its end and its fsync once the purger took the entry from the list.
func TestAFileWithAnEntryThatNamesNoSpaceIsNotStuck(t *testing.T) {
	left := func(t *testing.T) (h *mount, ino, fh uint64) {
		h, ino, fh = gapMount(t)
		h.resize(ino, 0)
		h.purgeNow(ino)
		h.apply(&meta.Txn{Ops: []meta.Op{meta.Put(h.m.key(nil, ino, meta.SlotPurge, nil), meta.AppendPurge(nil, meta.Purge{Settles: true}))}})
		h.crash()
		return h, ino, h.open(ino).Fh
	}
	t.Run("a truncate", func(t *testing.T) {
		h, ino, _ := left(t)
		h.peers = nil
		h.resize(ino, 0)
	})
	t.Run("a longer write", func(t *testing.T) {
		h, ino, fh := left(t)
		h.ok(h.write(ino, fh, 8192, pattern(4096)))
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		h.allZero(t, ino, fh, 0, 8192, "a file cut to nothing and grown")
		if got := h.attr(ino).Size; got != 12288 {
			t.Fatalf("the file is %d bytes long, want 12288", got)
		}
	})
	t.Run("a truncate up", func(t *testing.T) {
		h, ino, _ := left(t)
		h.resize(ino, 5000)
		if got := h.attr(ino).Size; got != 5000 {
			t.Fatalf("the file is %d bytes long, want 5000", got)
		}
	})
}
