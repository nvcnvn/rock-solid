package fsclient

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// restoredFile is two mounts of a file that a metadata restore brought back at size bytes, the first
// chunk of its old allocation, over eight chunks of bytes written since its export.
func restoredFile(t *testing.T, size uint64) (a, b *mount, ino uint64) {
	h, ino, _ := gapMount(t)
	exported := h.attr(ino)
	exported.Size = size
	key, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino, Tag: meta.InodeAttr})
	h.apply(&meta.Txn{Ops: []meta.Op{meta.Put(key, meta.RestoreValue(key, meta.AppendAttr(nil, &exported), 1))}})
	h.data[ino] = bytes.Repeat([]byte{9}, 8*core.ChunkSize)
	a, b = otherNode(h), otherNode(h)
	b.m.cfg.Session, b.unique = 11, 1_000_000
	a.m.gen, b.m.gen = 1, 1
	a.peers, b.peers = []*mount{a, b}, []*mount{a, b}
	return a, b, ino
}

func (h *mount) wantBytes(t *testing.T, ino, off uint64, want []byte, what string) {
	t.Helper()
	if got := h.read(ino, h.open(ino).Fh, off, uint32(len(want))); !bytes.Equal(got, want) {
		i := 0
		for i < len(got) && i < len(want) && got[i] == want[i] {
			i++
		}
		t.Fatalf("%s: read %d bytes at %d, want %d, the first other one at %d", what, len(got), off, len(want), i)
	}
}

// Past the size a file is restored to it reads zeros, however it grows: a truncate up, a write past
// its allocation, one into a hole that such a write left. Each planted bug shows bytes written after
// the export.
func TestARestoredFileThatGrowsReadsNoLaterBytes(t *testing.T) {
	const chunk = core.ChunkSize
	grow := func(p plants) (bad string) {
		h, other, ino := restoredFile(t, 4096)
		h.m.plant, other.m.plant = p, p
		fh := h.open(ino).Fh
		zero := func(off uint64, what string) {
			for _, m := range []*mount{h, other} {
				if got := m.read(ino, m.open(ino).Fh, off, 8192); bad == "" && !bytes.Equal(got, make([]byte, 8192)) {
					bad = what
				}
			}
		}
		h.ok(h.write(ino, fh, 5*chunk+100, pattern(100)))
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		zero(4096, "the rest of the chunk the restore left")
		zero(2*chunk-4096, "the hole a write skipped")
		h.ok(h.write(ino, fh, 3*chunk+100, pattern(100)))
		zero(3*chunk+8192, "a chunk of the hole, once written")
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 8 * chunk}}))
		zero(5*chunk+8192, "the chunk written")
		zero(7*chunk-4096, "a truncate up")
		h.wantBytes(t, ino, 5*chunk+100, pattern(100), "the first write")
		return bad
	}
	if bad := grow(plants{}); bad != "" {
		t.Fatalf("%s shows bytes written after the export", bad)
	}
	for what, p := range map[string]plants{"unclearedGrow": {unclearedGrow: true}, "unheldShown": {unheldShown: true}} {
		if grow(p) == "" {
			t.Errorf("the planted bug %s shows nothing", what)
		}
	}
}

// Below its restored size a file reads its chunks as they are, a hole of the export filled since
// among them, and goes on doing so once a write reaches the chunk.
func TestARestoredFileKeepsWhatItHoldsBelowItsSize(t *testing.T) {
	h, _, ino := restoredFile(t, 6*core.ChunkSize)
	fh := h.open(ino).Fh
	h.ok(h.write(ino, fh, 3*core.ChunkSize, pattern(4096)))
	h.wantBytes(t, ino, 3*core.ChunkSize, append(pattern(4096), bytes.Repeat([]byte{9}, 8192)...), "a chunk below the size")
}

// A node held its attributes from before another node added a chunk to a restored file and wrote it.
// Growing over that chunk, it spares the other's bytes, which the planted bug zeroes; and it reads
// them, which it would not by the attributes it held.
func TestAClearSparesWhatAnotherNodeWroteFirst(t *testing.T) {
	for _, planted := range []bool{false, true} {
		a, b, ino := restoredFile(t, 4096)
		afh, bfh := a.open(ino).Fh, b.open(ino).Fh
		a.m.plant.clearUnread = planted
		b.ok(b.write(ino, bfh, 3*core.ChunkSize, pattern(8192)))
		b.ok(b.sync(fuseproto.OpFsync, ino, bfh))
		a.ok(a.write(ino, afh, 3*core.ChunkSize+65536, pattern(4096)))
		a.ok(a.sync(fuseproto.OpFsync, ino, afh))
		got := b.read(ino, bfh, 3*core.ChunkSize, 8192)
		if lost := !bytes.Equal(got, pattern(8192)); lost != planted {
			t.Fatalf("planted %v: the other node's write lost %v", planted, lost)
		}
	}
	a, b, ino := restoredFile(t, 4096)
	a.ok(a.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 8 * core.ChunkSize}}))
	afh, bfh := a.open(ino).Fh, b.open(ino).Fh
	b.ok(b.write(ino, bfh, 3*core.ChunkSize, pattern(8192)))
	if got := a.read(ino, afh, 3*core.ChunkSize, 8192); !bytes.Equal(got, pattern(8192)) {
		t.Fatal("a read by attributes from before another node added the chunk misses its write")
	}
}

// A node that grows a restored file dies with its punches on their way. Another grows the file and
// commits, and then the punches land, once and again: its bytes stay. The planted bug zeroes them.
func TestALatePunchOfADeadNodesClearSparesWhatWasWrittenSince(t *testing.T) {
	for _, planted := range []bool{false, true} {
		a, b, ino := restoredFile(t, 4096)
		afh, bfh := a.open(ino).Fh, b.open(ino).Fh
		a.m.plant.clearUnversioned = planted
		a.held = true
		a.write(ino, afh, 2*core.ChunkSize, pattern(4096))
		var late []ChunkCall
		for range 100 {
			reads, txns, chunks := a.reads, a.sent, a.chunks
			a.reads, a.sent, a.chunks = nil, nil, nil
			for _, c := range chunks {
				if c.Punch != 0 {
					late = append(late, c)
				} else {
					a.answerChunk(c)
				}
			}
			for _, r := range reads {
				a.answerRead(r)
			}
			for _, s := range txns {
				a.answerTxn(s)
			}
			a.serve()
		}
		if len(late) == 0 {
			t.Fatal("the node sent no punch")
		}
		b.ok(b.write(ino, bfh, 2*core.ChunkSize, pattern(8192)))
		b.ok(b.sync(fuseproto.OpFsync, ino, bfh))
		for range 2 {
			for _, c := range late {
				b.answerChunk(c)
			}
		}
		got := b.read(ino, bfh, 2*core.ChunkSize, 8192)
		if lost := !bytes.Equal(got, pattern(8192)); lost != planted {
			t.Fatalf("planted %v: the write lost %v", planted, lost)
		}
	}
}

// A file made after the restore grows as one does in a cluster never restored, and so do the chunks a
// restored one adds where the disks hold nothing but for one small read each.
func TestOnlyARestoredFileAsksForTheChunksItAdds(t *testing.T) {
	calls := func(gen uint64) (reads, punches int) {
		h := newMount(t, Config{})
		h.peers, h.m.gen = []*mount{h}, gen
		ino, fh := h.create(meta.RootInode, "f")
		h.held = true
		h.write(ino, fh, core.ChunkSize, pattern(4096))
		for range 100 {
			rds, txns, chunks := h.reads, h.sent, h.chunks
			h.reads, h.sent, h.chunks = nil, nil, nil
			for _, c := range chunks {
				if c.Read && c.Off >= core.ChunkSize {
					reads++
				}
				if c.Punch != 0 {
					punches++
				}
				h.answerChunk(c)
			}
			for _, r := range rds {
				h.answerRead(r)
			}
			for _, s := range txns {
				h.answerTxn(s)
			}
			h.serve()
		}
		return reads, punches
	}
	if r, p := calls(0); r != 0 || p != 0 {
		t.Fatalf("a file no restore brought back asked for %d chunks and punched %d", r, p)
	}
	if r, p := calls(1); r != 1 || p != 0 {
		t.Fatalf("a restored file asked for %d chunks and punched %d, want 1 and 0", r, p)
	}
}
