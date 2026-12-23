package fsclient

import (
	"bytes"
	"fmt"
	"math/rand/v2"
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

// step answers the oldest call h holds: a read, then a Txn, then a chunk call; false when none is held.
func (h *mount) step() bool {
	switch {
	case len(h.reads) > 0:
		rd := h.reads[0]
		h.reads = h.reads[1:]
		h.answerRead(rd)
	case len(h.sent) > 0:
		s := h.sent[0]
		h.sent = h.sent[1:]
		h.answerTxn(s)
	case len(h.chunks) > 0:
		c := h.chunks[0]
		h.chunks = h.chunks[1:]
		h.answerChunk(c)
	default:
		return false
	}
	h.serve()
	return true
}

func (h *mount) allZero(t *testing.T, ino, fh, off uint64, n int, what string) {
	t.Helper()
	got := h.read(ino, fh, off, uint32(n))
	if len(got) != n {
		t.Fatalf("%s: %d bytes read, want %d", what, len(got), n)
	}
	for i, c := range got {
		if c != 0 {
			t.Fatalf("%s: byte %d reads %#x after a zero range over it answered success", what, off+uint64(i), c)
		}
	}
}

// Bytes a client wrote past the committed size, and never committed as its node died, are inside
// the range a later zero range names: once it answers success and raises the size over them they
// read as zeros.
func TestAZeroRangePastTheSizeZeroesBytesADeadClientLeft(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(4096)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	b := otherNode(h)
	b.ok(b.write(ino, b.open(ino).Fh, 8192, pattern(4096)))
	if a := h.attr(ino); a.Size != 4096 {
		t.Fatalf("the dead client's write is committed: size %d", a.Size)
	}
	h.ok(h.fallocate(ino, fh, 0, 16384, fuseproto.FallocZeroRange))
	if a := h.attr(ino); a.Size != 16384 {
		t.Fatalf("size %d", a.Size)
	}
	h.allZero(t, ino, fh, 0, 16384, "past the size")
}

// The same on one node: the daemon restarts after it acknowledged a write past the committed size,
// and the process then zeroes a range over that write.
func TestAZeroRangeAfterARestartZeroesTheProcesssOwnWrites(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(4096)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.ok(h.write(ino, fh, 8192, pattern(4096)))
	h.successor(h.m.Handles(nil), nil)
	h.errno(h.sync(fuseproto.OpFsync, ino, fh), EIO)
	h.ok(h.fallocate(ino, fh, 0, 16384, fuseproto.FallocZeroRange))
	h.allZero(t, ino, fh, 0, 16384, "after a restart")
}

// Another process of the node writes up to exactly the zero range's end while the size change reads
// the attributes, and keeps its file open. The zero range still moves the mtime before it answers,
// as a punch does.
func TestAZeroRangeMovesTheMtimeWhenALocalWriteReachesItsEnd(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(4096)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	other := h.open(ino).Fh
	before := h.attr(ino).Mtime
	h.held = true
	u := h.fallocate(ino, fh, 0, 8192, fuseproto.FallocZeroRange)
	for len(h.chunks) == 0 && h.step() {
	}
	h.step()
	w := h.write(ino, other, 4096, pattern(4096))
	for len(h.chunks) > 0 {
		c := h.chunks[0]
		h.chunks = h.chunks[1:]
		h.answerChunk(c)
		h.serve()
	}
	if !h.replied(w) || h.replied(u) {
		t.Fatal("the write did not land between the punch and the size change")
	}
	for h.step() {
	}
	h.held = false
	h.ok(u)
	if a := h.attr(ino); a.Mtime <= before {
		t.Fatalf("the zero range answered and the mtime is still %d", a.Mtime)
	}
}

// A zero range refused for space changes nothing, though this node last read the file longer than
// it is.
func TestAZeroRangeRefusedForSpaceZeroesNothingWithAStaleSize(t *testing.T) {
	const size = 8 << 20
	h := newMount(t, Config{Size: size})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(100000)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	b := otherNode(h)
	b.ok(b.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 5000}}))
	h.purgeNow(ino)
	g, gfh := b.create(meta.RootInode, "g")
	b.ok(b.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: g, Fh: gfh, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: size - 5000}}))
	h.ctx.Now += StatfsCache + 1
	h.statfs()
	u := h.fallocate(ino, fh, 0, 100000, fuseproto.FallocZeroRange)
	errno, _ := h.reply(u)
	c := b.open(ino).Fh
	got := b.read(ino, c, 0, 5000)
	t.Logf("errno %d size %d", errno, h.attr(ino).Size)
	if errno != 0 && !bytes.Equal(got, pattern(5000)) {
		t.Fatalf("refused with errno %d, but the bytes were zeroed", errno)
	}
}

// purgeOf is ino's pending purge entry, if any.
func (h *mount) purgeOf(ino uint64) (meta.Purge, bool) {
	key, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
	kvs := h.scanNow(Read{Start: key, End: append(bytes.Clone(key), 0), Limit: 1})
	if len(kvs) == 0 {
		return meta.Purge{}, false
	}
	p, err := meta.DecodePurge(kvs[0].Value)
	if err != nil {
		h.t.Fatal(err)
	}
	return p, true
}

// purgeNow runs ino's pending purge, if any, as the shard's leader does.
func (h *mount) purgeNow(ino uint64) {
	if p, ok := h.purgeOf(ino); ok {
		h.purges(ino, p)
	}
}

// purges frees the bytes p names of ino and removes the entry.
func (h *mount) purges(ino uint64, p meta.Purge) {
	if b := h.data[ino]; p.Start < uint64(len(b)) {
		clear(b[p.Start:min(uint64(len(b)), p.End*core.ChunkSize)])
	}
	h.purgeEnds(ino)
}

// Random writes, truncates, punches, allocations and zero ranges from two nodes, one after the
// other and each committed, read as the same calls on an array.
func TestZeroRangesReadAsOnAnArray(t *testing.T) {
	for seed := range uint64(60) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			r := rand.New(rand.NewPCG(seed, 212))
			cfg := Config{}
			if seed%2 == 1 {
				cfg = Config{Grants: granted(0, 1<<16), WriteBack: 4 << 20}
			}
			h := newMount(t, cfg)
			ino, fh := h.create(meta.RootInode, "f")
			b := otherNode(h)
			b.data = h.data
			ms, fhs := []*mount{h, b}, []uint64{fh, b.open(ino).Fh}
			var want []byte
			const top = 2*core.ChunkSize + 20000
			at := func() uint64 {
				base := []uint64{0, core.ChunkSize, 2 * core.ChunkSize, uint64(len(want))}[r.IntN(4)]
				d := []uint64{0, 1, 511, 4095, 4096, 4097, r.Uint64N(20000)}[r.IntN(7)]
				if r.IntN(2) == 0 {
					return base - min(base, d)
				}
				return min(base+d, top)
			}
			grow := func(n uint64) {
				if n > uint64(len(want)) {
					want = append(want, make([]byte, n-uint64(len(want)))...)
				}
			}
			var log []string
			for range 25 {
				i := r.IntN(2)
				m := ms[i]
				f := m.open(ino).Fh
				m.ok(m.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}))
				fhs[i] = f
				lo, hi := at(), at()
				if lo > hi {
					lo, hi = hi, lo
				}
				if lo == hi {
					hi++
				}
				op := r.IntN(7)
				log = append(log, fmt.Sprintf("%d:%d[%d,%d)", i, op, lo, hi))
				z := func() { clear(want[min(lo, uint64(len(want))):min(hi, uint64(len(want)))]) }
				switch op {
				case 0, 1:
					hi = min(hi, lo+30000)
					d := bytes.Repeat([]byte{byte(r.IntN(255) + 1)}, int(hi-lo))
					m.ok(m.write(ino, f, lo, d))
					grow(hi)
					copy(want[lo:], d)
				case 2:
					m.ok(m.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: lo}}))
					grow(lo)
					want = want[:lo:lo]
				case 3:
					m.ok(m.fallocate(ino, f, lo, hi-lo, fuseproto.FallocPunchHole|fuseproto.FallocKeepSize))
					z()
				case 4, 5:
					m.ok(m.fallocate(ino, f, lo, hi-lo, fuseproto.FallocZeroRange))
					z()
					grow(hi)
				case 6:
					m.ok(m.fallocate(ino, f, lo, hi-lo, zeroKeep))
					z()
				}
				if op == 0 && r.IntN(2) == 0 {
					mid := lo + (hi-lo)/2
					m.ok(m.fallocate(ino, f, mid, hi-lo, fuseproto.FallocZeroRange))
					grow(mid + hi - lo)
					clear(want[mid:min(uint64(len(want)), mid+hi-lo)])
				}
				m.ok(m.sync(fuseproto.OpFsync, ino, f))
				h.purgeNow(ino)
				if s := h.attr(ino).Size; s != uint64(len(want)) {
					t.Fatalf("size %d, want %d after %v", s, len(want), log)
				}
			}
			for i, m := range ms {
				f := m.open(ino).Fh
				var got []byte
				for len(got) < len(want) {
					d := m.read(ino, f, uint64(len(got)), MaxWrite)
					if len(d) == 0 {
						break
					}
					got = append(got, d...)
				}
				if !bytes.Equal(got, want) {
					k := 0
					for k < min(len(got), len(want)) && got[k] == want[k] {
						k++
					}
					t.Fatalf("node %d differs at %d of %d/%d after %v", i, k, len(got), len(want), log)
				}
			}
		})
	}
}

// The daemon stops after every call a zero range makes, and the kernel sends it again: it ends
// zeroed and grown, and a write acknowledged after it answered stays.
func TestAZeroRangeResentAfterEveryCrashPointEndsWhole(t *testing.T) {
	for stop := range 12 {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, pattern(10000)))
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		h.held = true
		u := h.fallocate(ino, fh, 5000, 15000, fuseproto.FallocZeroRange)
		done := false
		for range stop {
			if !h.step() {
				done = true
				break
			}
		}
		hs := h.m.Handles(nil)
		h.held = false
		h.reads, h.sent, h.chunks = nil, nil, nil
		if done {
			t.Logf("%d calls in all", stop-1)
			return
		}
		h.successor(hs, nil)
		h.replies = nil
		h.ok(h.resend(fuseproto.Request{Opcode: fuseproto.OpFallocate, Unique: u, NodeID: ino, Fh: fh, Offset: 5000, Length: 15000, OpFlags: fuseproto.FallocZeroRange}))
		h.ok(h.write(ino, fh, 6000, pattern(100)))
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		want := append(pattern(5000), make([]byte, 15000)...)
		copy(want[6000:], pattern(100))
		b := otherNode(h)
		if got := b.read(ino, b.open(ino).Fh, 0, 30000); !bytes.Equal(got, want) {
			t.Fatalf("stopped after %d calls: %d bytes read, want %d as asked", stop, len(got), len(want))
		}
	}
	t.Fatal("the zero range never ended")
}

// A zero range past the size overwrites what another live client wrote inside it before the call,
// as a write of zeros would, and nothing else of that client's: not its bytes past the range's end
// in the same block, nor a write it sends once the call answered, which its fsync then commits.
func TestAZeroRangePastTheSizeKeepsALiveClientsOtherWrites(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(4096)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	b := otherNode(h)
	bfh := b.open(ino).Fh
	b.ok(b.write(ino, bfh, 8192, pattern(10000)))
	if a := h.attr(ino); a.Size != 4096 {
		t.Fatalf("the other client's write is committed: size %d", a.Size)
	}
	h.ok(h.fallocate(ino, fh, 4096, 12904, fuseproto.FallocZeroRange))
	b.ok(b.write(ino, bfh, 5000, pattern(700)))
	b.ok(b.sync(fuseproto.OpFsync, ino, bfh))
	want := make([]byte, 18192)
	copy(want, pattern(4096))
	copy(want[5000:], pattern(700))
	copy(want[17000:], pattern(10000)[17000-8192:])
	if got := h.read(ino, h.open(ino).Fh, 0, 20000); !bytes.Equal(got, want) {
		t.Fatalf("%d bytes read, not the %d the other client's later and outer writes leave", len(got), len(want))
	}
}

// A zero range after a restart, which waits for the mount's first sum of the volume's usage, fails
// once that read does, with nothing zeroed, rather than ask again for ever under the inode's lock.
func TestAZeroRangeWhoseUsageSumFailsEnds(t *testing.T) {
	h := newMount(t, Config{Size: 8 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(10000)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.successor(h.m.Handles(nil), nil)
	h.held = true
	u := h.fallocate(ino, fh, 0, 20000, fuseproto.FallocZeroRange)
	for n := 0; len(h.reads) > 0; n++ {
		if n == 20 {
			t.Fatal("the zero range still asks for the usage after 20 reads")
		}
		rd := h.reads[0]
		h.reads = h.reads[1:]
		if h.m.use.summing {
			h.m.ReadFailed(&h.ctx, rd.Token, &h.out)
		} else {
			h.answerRead(rd)
		}
		h.serve()
	}
	h.held = false
	h.errno(u, EIO)
	if got := h.read(ino, fh, 0, 12000); !bytes.Equal(got, pattern(10000)) {
		t.Fatalf("a refused zero range left %d bytes changed", len(got))
	}
}

// A process holding a file's lock zeroes a range past the size over its own writes and unlocks:
// the next holder, on another node with the file open since before, reads the zeros and the size.
func TestAZeroRangeUnderALockShowsToTheNextHolder(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	b := otherNode(h)
	bfh := b.open(ino).Fh
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	h.ok(h.write(ino, fh, 0, pattern(6000)))
	h.ok(h.fallocate(ino, fh, 1000, 9000, fuseproto.FallocZeroRange))
	b.errno(b.send(lk(fuseproto.OpSetlk, ino, bfh, 2, 0, wholeFile, fuseproto.LockRead, false)), EAGAIN)
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false)))
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 2, 0, wholeFile, fuseproto.LockRead, false)))
	b.ok(b.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}))
	want := append(pattern(1000), make([]byte, 9000)...)
	if got := b.read(ino, bfh, 0, 12000); !bytes.Equal(got, want) {
		t.Fatalf("the next holder reads %d bytes, want 10000, zero from 1000", len(got))
	}
}

// A direct handle, whose READs no attribute request precedes, reads the zeros and the size of a zero
// range its node sent, and of another node's once it holds the file's lock.
func TestADirectReadSeesAZeroRange(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(6000)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.ok(h.write(ino, fh, 6000, pattern(10)))
	h.successor(h.m.Handles(nil), nil)
	o := h.open(ino)
	h.errno(h.sync(fuseproto.OpFsync, ino, o.Fh), EIO)
	if got := h.read(ino, o.Fh, 0, 20000); o.Flags&fuseproto.OpenDirectIO == 0 || !bytes.Equal(got, pattern(6000)) {
		t.Fatalf("flags %#x, %d bytes read, want a direct handle and 6000", o.Flags, len(got))
	}
	h.ok(h.fallocate(ino, o.Fh, 3000, 7000, fuseproto.FallocZeroRange))
	want := append(pattern(3000), make([]byte, 7000)...)
	if got := h.read(ino, o.Fh, 0, 20000); !bytes.Equal(got, want) {
		t.Fatalf("the direct handle reads %d bytes, want 10000, zero from 3000", len(got))
	}
	b := otherNode(h)
	b.ok(b.fallocate(ino, b.open(ino).Fh, 1000, 11000, fuseproto.FallocZeroRange))
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, o.Fh, 1, 0, wholeFile, fuseproto.LockRead, false)))
	want = append(pattern(1000), make([]byte, 11000)...)
	if got := h.read(ino, o.Fh, 0, 20000); !bytes.Equal(got, want) {
		t.Fatalf("under the lock the direct handle reads %d bytes, want 12000, zero from 1000", len(got))
	}
}

// A zero range punches nothing past alloc_end, where a zero block would lie outside what a purge
// frees, and under KEEP_SIZE nothing past the size.
func TestAZeroRangesPunchStopsAtItsBound(t *testing.T) {
	for mode, bound := range map[uint32]uint64{fuseproto.FallocZeroRange: core.ChunkSize, zeroKeep: 4096} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, pattern(4096)))
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		if a := h.attr(ino); a.AllocEnd != 1 {
			t.Fatalf("alloc_end %d", a.AllocEnd)
		}
		h.held = true
		h.fallocate(ino, fh, 100, core.ChunkSize+5000, mode)
		n := 0
		for _, c := range drainHeld(h) {
			if c.Punch != 0 {
				n++
				if c.Off+c.Punch > bound {
					t.Errorf("mode %#x: a punch [%d, +%d) past %d", mode, c.Off, c.Punch, bound)
				}
			}
		}
		if n != 1 {
			t.Errorf("mode %#x: %d punches", mode, n)
		}
	}
}

// Another node truncates the file between the punch and the size change, this node reads the new
// size meanwhile, and the volume has no room left: the zero range, its bytes zeroed, still succeeds.
func TestAZeroRangeIsNotRefusedAfterItsPunch(t *testing.T) {
	const size = 8 << 20
	h := newMount(t, Config{Size: size})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(100000)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	b := otherNode(h)
	h.held = true
	u := h.fallocate(ino, fh, 0, 100000, fuseproto.FallocZeroRange)
	for len(h.chunks) == 0 && h.step() {
	}
	b.ok(b.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 5000}}))
	b.purgeNow(ino)
	g, gfh := b.create(meta.RootInode, "g")
	b.ok(b.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: g, Fh: gfh, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: size - 5000}}))
	h.ctx.Now += StatfsCache + 1
	h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
	h.send(fuseproto.Request{Opcode: fuseproto.OpStatfs})
	for len(h.reads) > 0 {
		rd := h.reads[0]
		h.reads = h.reads[1:]
		h.answerRead(rd)
		h.serve()
	}
	for h.step() {
	}
	h.held = false
	h.ok(u)
	h.allZero(t, ino, fh, 0, 100000, "truncated meanwhile")
}
