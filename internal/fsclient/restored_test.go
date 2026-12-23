package fsclient

import (
	"bytes"
	"encoding/binary"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// steps answers what h, which holds its calls, waits for until nothing is left, each chunk call through chunk.
func (h *mount) steps(chunk func(c ChunkCall)) {
	h.t.Helper()
	for range 100_000 {
		reads, txns, chunks := h.reads, h.sent, h.chunks
		if len(reads)+len(txns)+len(chunks) == 0 {
			return
		}
		h.reads, h.sent, h.chunks = nil, nil, nil
		for _, c := range chunks {
			chunk(c)
		}
		for _, r := range reads {
			h.answerRead(r)
		}
		for _, s := range txns {
			h.answerTxn(s)
		}
		h.serve()
	}
	h.t.Fatal("its calls never end")
}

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
		a.steps(func(c ChunkCall) {
			if c.Punch != 0 {
				late = append(late, c)
			} else {
				a.answerChunk(c)
			}
		})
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
		h.steps(func(c ChunkCall) {
			if c.Read && c.Off >= core.ChunkSize {
				reads++
			}
			if c.Punch != 0 {
				punches++
			}
			h.answerChunk(c)
		})
		return reads, punches
	}
	if r, p := calls(0); r != 0 || p != 0 {
		t.Fatalf("a file no restore brought back asked for %d chunks and punched %d", r, p)
	}
	if r, p := calls(1); r != 1 || p != 0 {
		t.Fatalf("a restored file asked for %d chunks and punched %d, want 1 and 0", r, p)
	}
}

// newVolumeMount is a mount of the first volume made after a cluster's first restore, under the ID
// the restored counter hands out.
func newVolumeMount(t *testing.T) *mount {
	t.Helper()
	h := newMount(t, Config{})
	f := meta.FS{}
	f.Volume = uint32(binary.BigEndian.Uint64(meta.VolumeCounter(1).Value))
	if err := f.Root(&rootAttr); err != nil {
		t.Fatal(err)
	}
	if r := h.apply(&f.Txn); r.FailedCheck != -1 {
		t.Fatal(r)
	}
	h.m = New(Config{Volume: f.Volume, Session: 7, Mount: 1, SlotLimit: 1 << 20})
	h.m.left, h.m.gen = meta.SessionLease, 1
	h.m.node(meta.RootInode).attr = rootAttr
	return h
}

// A file of a volume made after the restore is no restored one, though the volume's own numbers start
// from the first generation: it asks the disks for nothing it adds. After the next restore it is one.
func TestAFileOfAVolumeMadeAfterTheRestoreClearsNothing(t *testing.T) {
	h := newVolumeMount(t)
	ino, fh := h.create(meta.RootInode, "f")
	h.held = true
	h.write(ino, fh, core.ChunkSize, pattern(4096))
	h.steps(func(c ChunkCall) {
		if c.Read {
			t.Errorf("the write asked for the chunk at %d", c.Off)
		}
		h.answerChunk(c)
	})
	if h.m.gen = 2; !h.m.restored(ino) {
		t.Fatal("after a second restore the file counts as one made since")
	}
}

// A list names a number that a volume made after the restore has yet to hand out, so nothing of it
// is lost: a purge of it would take what the file that gets the number writes, its fsync answered 0.
func TestANumberStillToBeHandedOutIsNoLostFile(t *testing.T) {
	h := newVolumeMount(t)
	first, _ := h.create(meta.RootInode, "first")
	next, volume := first+1, h.m.cfg.Volume
	entry, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: volume, Inode: next >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: next})
	if meta.RestoredFile(volume, next, h.m.gen) {
		ops := meta.FreeLostFile(volume, next, meta.Purge{End: 1})
		h.apply(&meta.Txn{Ops: ops[:]})
	}
	ino, fh := h.create(meta.RootInode, "second")
	if ino != next {
		t.Fatalf("the next file is %#x, want %#x", ino, next)
	}
	h.ok(h.write(ino, fh, 0, pattern(8192)))
	if len(h.scanNow(Read{Start: entry, End: append(bytes.Clone(entry), 0), Limit: 1})) > 0 {
		h.m.Drain(&h.ctx, &meta.DrainAsk{Term: 1, ID: 1, Volume: volume, Inode: ino}, &h.out)
		h.serve()
		h.punch(ino, entry)
	}
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.wantBytes(t, ino, 0, pattern(8192), "a file written and fsynced")
}

// A read or a punch of a clear that fails fails its write alone: the file shows nothing newer than
// the export after it, from either node, and the next write goes through.
func TestAClearThatFailsMidwayShowsNothing(t *testing.T) {
	for _, punch := range []bool{false, true} {
		for at := range 3 {
			a, b, ino := restoredFile(t, 4096)
			afh := a.open(ino).Fh
			a.ok(a.write(ino, afh, core.ChunkSize, pattern(4096)))
			a.ok(a.sync(fuseproto.OpFsync, ino, afh))
			a.held = true
			u := a.write(ino, afh, 5*core.ChunkSize, pattern(4096))
			n, failed := 0, false
			a.steps(func(c ChunkCall) {
				if punch && c.Punch != 0 || !punch && c.Read {
					if n++; n == at+1 {
						failed = true
						a.m.ChunkDone(&a.ctx, &chunkstore.Completion{Token: c.Token, Off: c.Off, Len: uint32(c.len()), Status: chunkstore.StatusNoSpace}, &a.out)
						return
					}
				}
				a.answerChunk(c)
			})
			a.held = false
			if errno, _ := a.reply(u); failed != (errno != 0) {
				t.Fatalf("punch %v, call %d: failed %v, errno %d", punch, at, failed, errno)
			}
			for _, m := range []*mount{a, b} {
				m.ok(m.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 8 * core.ChunkSize}}))
				fh := m.open(ino).Fh
				m.ok(m.write(ino, fh, 5*core.ChunkSize, pattern(4096)))
				m.ok(m.sync(fuseproto.OpFsync, ino, fh))
				for c := uint64(1); c < 8; c++ {
					want := make([]byte, 8192)
					if c == 1 || c == 5 {
						copy(want, pattern(4096))
					}
					m.wantBytes(t, ino, c*core.ChunkSize, want, "after a clear that failed")
				}
			}
		}
	}
}

// A file whose export held chunks past its size, as a raise takes up to 16, keeps them, so no raise
// clears them: a growth over them reads zeros by its look at the gap.
func TestAnAllocationPastTheRestoredSizeReadsZeros(t *testing.T) {
	for _, write := range []bool{false, true} {
		a, b, ino := restoredFile(t, 4096)
		at := a.attr(ino)
		at.AllocEnd = 6
		a.setAttr(ino, at)
		fh := a.open(ino).Fh
		if write {
			a.ok(a.write(ino, fh, 7*core.ChunkSize, pattern(4096)))
		} else {
			a.ok(a.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 8 * core.ChunkSize}}))
		}
		a.ok(a.sync(fuseproto.OpFsync, ino, fh))
		for _, m := range []*mount{a, b} {
			for off := uint64(4096); off < 7*core.ChunkSize; off += 1 << 20 {
				m.wantBytes(t, ino, off, make([]byte, 8192), "past the restored size")
			}
		}
	}
}

// A write that lands in a chunk the file holds, while another write clears the ones it adds, moves
// the size and no chunk: the clear reads each of its chunks once.
func TestAClearGoesOnBesideTheNodesOwnWrites(t *testing.T) {
	a, _, ino := restoredFile(t, 4096)
	fh := a.open(ino).Fh
	a.held = true
	a.write(ino, fh, 7*core.ChunkSize, pattern(4096))
	next, asked := uint64(4096), map[uint64]int{}
	a.steps(func(c ChunkCall) {
		if c.Read {
			asked[c.Off/core.ChunkSize]++
		}
		if (c.Read || c.Punch != 0) && next < 65536 {
			a.write(ino, fh, next, pattern(4096))
			a.serve()
			next += 4096
		}
		a.answerChunk(c)
	})
	if len(asked) == 0 || next == 4096 {
		t.Fatalf("the clear asked for %d chunks beside %d bytes written", len(asked), next-4096)
	}
	for c, n := range asked {
		if n != 1 {
			t.Errorf("chunk %d was asked for %d times", c, n)
		}
	}
}

// A clear whose chunk's placement group is short of disks holds the file, and a drain behind it waits
// as long: the mount says so, naming that chunk, as its node is healthy.
func TestAMountSaysItsDrainWaitsForAClear(t *testing.T) {
	for _, punch := range []bool{false, true} {
		h, _, ino := restoredFile(t, 4096)
		fh := h.open(ino).Fh
		h.held, h.regs = true, nil
		h.write(ino, fh, 5*core.ChunkSize, pattern(4096))
		var stuck []ChunkCall
		h.steps(func(c ChunkCall) {
			if (punch && c.Punch != 0 || !punch && c.Read) && c.Off/core.ChunkSize == 5 {
				stuck = append(stuck, c)
				return
			}
			h.answerChunk(c)
		})
		if len(stuck) != 1 {
			t.Fatalf("punch %v: the clear waits for %+v", punch, stuck)
		}
		var words []uint32
		for range 2 {
			h.m.Drain(&h.ctx, &meta.DrainAsk{Term: 3, ID: 1, Volume: vol, Inode: ino}, &h.out)
			h.serve()
		}
		for _, rd := range h.regs {
			if rd.Reg == meta.RegDraining {
				words = append(words, rd.Chunk)
			}
		}
		if !slices.Equal(words, []uint32{5}) {
			t.Errorf("punch %v: asked twice, the mount said its drain waits for chunks %v, want 5 once", punch, words)
		}
	}
}
