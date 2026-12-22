package fsclient

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

const zeroKeep = fuseproto.FallocZeroRange | fuseproto.FallocKeepSize

// A zero range from a node that last read the file empty zeroes its bytes below the size another
// node committed, and none outside; past the size it raises the size to its end, or under KEEP_SIZE
// leaves it. Each moves the mtime, so another node's next open drops its pages.
func TestAZeroRangeZeroesItsBytesAndRaisesTheSize(t *testing.T) {
	const size = 10000
	for _, c := range []struct {
		name         string
		off, n, want uint64
		mode         uint32
	}{
		{"inside", 100, 200, size, fuseproto.FallocZeroRange},
		{"inside, KEEP_SIZE", 100, 200, size, zeroKeep},
		{"to the size", 5000, size - 5000, size, fuseproto.FallocZeroRange},
		{"across the size", 9000, 9000, 18000, fuseproto.FallocZeroRange},
		{"across the size, KEEP_SIZE", 9000, 9000, size, zeroKeep},
		{"past the size", 20000, 1000, 21000, fuseproto.FallocZeroRange},
		{"past the size, KEEP_SIZE", 20000, 1000, size, zeroKeep},
		{"across chunks", 4096, 2 * core.ChunkSize, 4096 + 2*core.ChunkSize, fuseproto.FallocZeroRange},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newMount(t, Config{})
			ino, fh := h.create(meta.RootInode, "f")
			b := otherNode(h)
			bfh := b.open(ino).Fh
			b.ok(b.write(ino, bfh, 0, pattern(size)))
			b.ok(b.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: bfh}))
			before := h.attr(ino)
			h.now += 1e9
			h.ok(h.fallocate(ino, fh, c.off, c.n, c.mode))
			a := h.attr(ino)
			if a.Size != c.want {
				t.Fatalf("size %d, want %d", a.Size, c.want)
			}
			if c.off < size && a.Mtime <= before.Mtime {
				t.Errorf("mtime %d, was %d", a.Mtime, before.Mtime)
			}
			want := append(pattern(size), make([]byte, c.want-size)...)
			clear(want[min(c.off, c.want):min(c.off+c.n, c.want)])
			var got []byte
			for r := b.open(ino).Fh; uint64(len(got)) < c.want; {
				d := b.read(ino, r, uint64(len(got)), MaxWrite)
				if len(d) == 0 {
					break
				}
				got = append(got, d...)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("another node reads %d bytes, not the %d zeroed as asked", len(got), len(want))
			}
		})
	}
}

// A zero range of the node's own writes, buffered or not yet committed, zeroes them and keeps the
// size they reached.
func TestAZeroRangeReachesTheNodesBufferedWrites(t *testing.T) {
	h := newMount(t, Config{Grants: granted(0, 64), WriteBack: 1 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(8000)))
	h.ok(h.fallocate(ino, fh, 1000, 3000, fuseproto.FallocZeroRange))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: fh}))
	want := pattern(8000)
	clear(want[1000:4000])
	b := otherNode(h)
	if got := b.read(ino, b.open(ino).Fh, 0, 8192); !bytes.Equal(got, want) {
		t.Fatalf("another node reads %d bytes, want 8000 with 1000 to 3999 zero", len(got))
	}
}

// A zero range that would pass the volume's size or the largest file fails before it zeroes
// anything, a sum of the volume's usage in flight or not.
func TestAZeroRangeWithNoRoomChangesNothing(t *testing.T) {
	const size = 8 << 20
	h := newMount(t, Config{Size: size})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(10000)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: fh}))
	before := h.attr(ino)
	h.errno(h.fallocate(ino, fh, 0, size+1, fuseproto.FallocZeroRange), ENOSPC)
	h.ctx.Now += StatfsCache + 1
	h.errno(h.fallocate(ino, fh, 0, size+1, fuseproto.FallocZeroRange), ENOSPC)
	h.errno(h.fallocate(ino, fh, 0, 1<<62, fuseproto.FallocZeroRange), EFBIG)
	if got := h.read(ino, fh, 0, 12000); !bytes.Equal(got, pattern(10000)) || h.attr(ino) != before {
		t.Fatalf("a refused zero range left attributes %+v, was %+v, and %d bytes", h.attr(ino), before, len(got))
	}
	h.ctx.Now += StatfsCache + 1
	h.ok(h.fallocate(ino, fh, 0, size, fuseproto.FallocZeroRange))
	if a := h.attr(ino); a.Size != size {
		t.Fatalf("size %d after a zero range of the whole volume, want %d", a.Size, size)
	}
}

// A zero range in the file's hole sends no chunk a punch: a partial punch there writes a zero block
// no purge frees.
func TestAZeroRangeInTheHoleSendsNoPunch(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("a")))
	h.ok(h.write(ino, fh, 64<<20, []byte("b")))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: fh}))
	a := h.attr(ino)
	if a.HoleLo >= a.HoleHi {
		t.Fatalf("no hole: %+v", a)
	}
	h.held = true
	h.fallocate(ino, fh, a.HoleLo*core.ChunkSize+100, 200, fuseproto.FallocZeroRange)
	for _, c := range drainHeld(h) {
		if c.Punch != 0 {
			t.Fatalf("a punch of [%d, +%d) in the hole %d to %d", c.Off, c.Punch, a.HoleLo, a.HoleHi)
		}
	}
}
