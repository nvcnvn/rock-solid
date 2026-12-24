package fsclient

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

const cutTo, ownFrom, ownEnd = 5632, 8328, 10424

// cutUnderAWrite is a file whose bytes up to 7760 node A wrote and synced, and node B's write from ownFrom to
// ownEnd, acknowledged and not committed. A then cuts the file as cut does, and the purge has yet to run, so the
// disks still hold what the cut took.
func cutUnderAWrite(t *testing.T, cfg Config, cut func(a, b *mount, ino uint64)) (a, b *mount, ino, bfh uint64) {
	b = newMount(t, cfg)
	ino, bfh = b.create(meta.RootInode, "f")
	a = otherNode(b)
	a.appendClose(ino, 0, string(pattern(7760)))
	b.ok(b.write(ino, b.open(ino).Fh, ownFrom, pattern(ownEnd-ownFrom)))
	cut(a, b, ino)
	if _, ok := b.purgeOf(ino); !ok {
		t.Fatal("the cut left no purge pending")
	}
	return a, b, ino, bfh
}

// purgeRuns drains node B for the pending purge of ino, runs it, and answers what waited for it.
func (h *mount) purgeRuns(ino uint64) {
	h.m.Drain(&h.ctx, h.ask(ino), &h.out)
	h.serve()
	h.purgeNow(ino)
}

// wantNoCutBytes checks what READs and a copy through fh give of ino past size, which a cut left: zeros, or an end.
func (h *mount) wantNoCutBytes(when string, ino, fh, size uint64) {
	h.t.Helper()
	for _, off := range []uint64{0, 4096, 6968, ownFrom} {
		got := h.read(ino, fh, off, 12288)
		if past := got[min(uint64(len(got)), max(off, size)-off):]; lastSet(past) != 0 {
			h.t.Errorf("%s, a read at %d gives %d bytes past the cut to %d, not all zero", when, off, len(past), size)
		}
		if n := uint64(len(got)); off < size && (n < size-off || !bytes.Equal(got[:size-off], pattern(7760)[off:size])) {
			h.t.Errorf("%s, a read at %d gives %d bytes, not those the cut to %d left", when, off, n, size)
		}
	}
	to, tfh := h.create(meta.RootInode, "copy "+when)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpCopyFileRange, NodeID: ino, Fh: fh, Offset: 6968, OutNodeID: to, OutFh: tfh, Length: 552}))
	h.ok(h.sync(fuseproto.OpFsync, to, tfh))
	if lastSet(h.data[to]) != 0 {
		h.t.Errorf("%s, a copy of the bytes at 6968 took ones the cut to %d took", when, size)
	}
}

// Node B wrote past the end of a file and has not committed it when another process cuts the file below bytes
// that node A wrote before. A process of B that opens the file then, the purge still to run, finds none of the cut
// bytes: not where they lie on the disks below B's own write. What B writes once the purge ran is kept, over zeros.
func TestAnOpenAfterACutReadsNoCutBytesUnderItsNodesWrite(t *testing.T) {
	resize := func(h *mount, ino, to uint64) { h.resize(ino, to) }
	for _, c := range []struct {
		name string
		size uint64
		cut  func(a, b *mount, ino uint64)
	}{
		{"a truncate", cutTo, func(a, _ *mount, ino uint64) { resize(a, ino, cutTo) }},
		{"two truncates", cutTo, func(a, _ *mount, ino uint64) { resize(a, ino, 7000); resize(a, ino, cutTo) }},
		{"a truncate and a chmod", cutTo, func(a, _ *mount, ino uint64) {
			resize(a, ino, cutTo)
			askChmod(a, ino, 0)
		}},
		{"an open with O_TRUNC", 0, func(a, _ *mount, _ uint64) { a.ok(a.send(truncOpen)) }},
		{"a truncate of the same node", cutTo, func(_, b *mount, ino uint64) { resize(b, ino, cutTo) }},
		{"a truncate, its file's owner new", cutTo, func(a, b *mount, ino uint64) {
			resize(a, ino, cutTo)
			b.m.Reclaim(nil)
		}},
	} {
		for _, writeBack := range []bool{false, true} {
			t.Run(c.name+map[bool]string{false: ", writing through", true: ", writing back"}[writeBack], func(t *testing.T) {
				cfg := Config{}
				if writeBack {
					cfg = Config{Grants: granted(0, 1<<10), WriteBack: 1 << 20}
				}
				a, b, ino, bfh := cutUnderAWrite(t, cfg, c.cut)
				fh := b.open(ino).Fh
				b.wantNoCutBytes("before the purge", ino, fh, c.size)
				b.wantNoCutBytes("before it by the writer's handle", ino, bfh, c.size)
				b.purgeRuns(ino)
				b.wantNoCutBytes("after the purge", ino, fh, c.size)
				b.ok(b.write(ino, fh, 9000, pattern(1000)))
				if got := b.read(ino, fh, 9000, 4096); !bytes.Equal(got, pattern(1000)) {
					t.Errorf("node B reads %d bytes of the 1000 it wrote after the purge", len(got))
				}
				b.ok(b.sync(fuseproto.OpFsync, ino, fh))
				want := make([]byte, 10000)
				copy(want, pattern(7760)[:c.size])
				copy(want[9000:], pattern(1000))
				if got := a.read(ino, a.open(ino).Fh, 0, 12288); !bytes.Equal(got, want) {
					t.Errorf("node A reads %d bytes, not the %d the cut left, zeros and what B wrote after it", len(got), c.size)
				}
			})
		}
	}
}

// Planted readPastPurge, a read of the node's own write takes the cut bytes below it from the disks (neg-read-past-purge).
func TestAReadThatSkipsThePurgeEntryShowsCutBytes(t *testing.T) {
	for _, planted := range []bool{false, true} {
		_, b, ino, _ := cutUnderAWrite(t, Config{}, func(a, _ *mount, ino uint64) { a.resize(ino, cutTo) })
		b.m.plant.readPastPurge = planted
		if shows := lastSet(b.read(ino, b.open(ino).Fh, 6968, 552)) != 0; shows != planted {
			t.Errorf("planted %v: the read shows the cut bytes: %v", planted, shows)
		}
	}
}

// A settle's purge cuts no write a node acknowledged, so a node goes on reading its own past the size while one is
// pending, unless settleHides is planted. So it does while a chmod on another node is all that happened to the file.
func TestANodeReadsItsOwnWriteWhileASettleIsPending(t *testing.T) {
	for _, c := range []struct{ settles, planted bool }{{false, false}, {true, false}, {true, true}} {
		settles := c.settles
		h, ino, fh := gapMount(t)
		h.m.plant.settleHides = c.planted
		h.ok(h.write(ino, fh, 4096, pattern(4096)))
		other := otherNode(h)
		if settles {
			f, a := meta.FS{Volume: vol}, h.attr(ino)
			if err := f.Settle(ino, &a, a.Ctime+1); err != nil {
				t.Fatal(err)
			}
			h.apply(&f.Txn)
		} else {
			askChmod(other, ino, 0)
		}
		if got := h.read(ino, h.open(ino).Fh, 4096, 4096); bytes.Equal(got, pattern(4096)) == c.planted {
			t.Errorf("settling %v, planted %v: the node reads %d bytes of the 4096 it wrote", settles, c.planted, len(got))
		}
	}
}

// A READ's look at the purge entry is answered late: the purge ran meanwhile and the node wrote past the size
// again. The READ, which another process sent before, takes nothing from that write.
func TestALateLookAtAPurgeHidesNoWriteMadeSince(t *testing.T) {
	_, b, ino, fh := cutUnderAWrite(t, Config{}, func(a, _ *mount, ino uint64) { a.resize(ino, cutTo) })
	fh2 := b.open(ino).Fh
	b.held = true
	u := b.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh2, Offset: 0, Size: 12288})
	late := b.reads
	b.reads = nil
	if len(late) != 1 {
		t.Fatalf("the READ sent %d reads, want its look at the purge entry", len(late))
	}
	pending := b.scanNow(late[0])
	b.held = false
	b.purgeRuns(ino)
	b.ok(b.write(ino, fh, 9000, pattern(1000)))
	b.m.ReadDone(&b.ctx, late[0].Token, pending, &b.out)
	b.serve()
	want := make([]byte, 10000)
	copy(want, pattern(cutTo))
	copy(want[9000:], pattern(1000))
	if got := b.ok(u); !bytes.Equal(got, want) {
		t.Errorf("the READ gives %d bytes, not the cut file and the node's write after it", len(got))
	}
}

// An fallocate past the size a truncate on another node left waits for its purge, whose drain cuts the node's own
// write. It makes the file as long as it asked, not as long as that write was.
func TestAnAllocationAfterACutGrowsTheFileToWhatItAsked(t *testing.T) {
	for _, mode := range []uint32{0, fuseproto.FallocZeroRange} {
		a, b, ino, _ := cutUnderAWrite(t, Config{}, func(a, _ *mount, ino uint64) { a.resize(ino, cutTo) })
		fh := b.open(ino).Fh
		b.held = true
		u := b.fallocate(ino, fh, 0, 6000, mode)
		for range 50 {
			b.step()
		}
		b.m.Drain(&b.ctx, b.ask(ino), &b.out)
		b.serve()
		for range 50 {
			b.step()
		}
		if b.replied(u) {
			t.Fatalf("mode %#x: the allocation ended with the purge pending", mode)
		}
		b.purgeNow(ino)
		for range 50 {
			b.step()
		}
		b.held = false
		b.ok(u)
		if s := b.attr(ino).Size; s != 6000 {
			t.Errorf("mode %#x: the file is %d bytes long after an allocation up to 6000 of one cut to %d", mode, s, cutTo)
		}
		if got := a.read(ino, a.open(ino).Fh, cutTo, 12288); lastSet(got) != 0 {
			t.Errorf("mode %#x: the allocation shows bytes the truncate cut", mode)
		}
	}
}

// A daemon restarts with a WRITE past the end in hand, its bytes on the disks or not, and another node cuts the
// file before the kernel sends the WRITE again. No process reads what was cut, and the WRITE, answered once
// the purge ran, is kept.
func TestAWriteSentAgainOverACutIsKeptAndShowsNoCutBytes(t *testing.T) {
	for _, landed := range []bool{false, true} {
		b := newMount(t, Config{})
		ino, _ := b.create(meta.RootInode, "f")
		a := otherNode(b)
		a.appendClose(ino, 0, string(pattern(7760)))
		fh := b.open(ino).Fh
		b.ok(b.write(ino, fh, 7760, pattern(8)))
		b.held = true
		req := fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Offset: ownFrom, Size: ownEnd - ownFrom, Data: pattern(ownEnd - ownFrom)}
		req.Unique = b.send(req)
		for len(b.chunks) == 0 && b.step() {
		}
		if len(b.chunks) != 1 {
			t.Fatalf("%d chunk writes in flight, want the WRITE's", len(b.chunks))
		}
		if landed {
			b.answerChunk(b.chunks[0])
		}
		hs := b.m.Handles(nil)
		b.restart()
		b.m.nextFh = 1 << 40
		b.m.adopt(hs, &b.out)
		b.reads, b.sent, b.chunks = nil, nil, nil
		a.resize(ino, cutTo)
		u := b.resend(req)
		for range 50 {
			b.step()
		}
		if b.replied(u) {
			t.Fatalf("landed %v: the WRITE was answered with the purge pending", landed)
		}
		waits := b.reads
		b.reads, b.held = nil, false
		b.sync(fuseproto.OpFsync, ino, fh) // Tells the loss of the write before the restart, until which every read fails.
		if got := b.read(ino, b.open(ino).Fh, 6968, 552); lastSet(got) != 0 {
			t.Errorf("landed %v: a read below the WRITE finds bytes the truncate cut", landed)
		}
		b.purgeRuns(ino)
		for _, rd := range waits {
			b.answerRead(rd)
		}
		b.serve()
		b.ok(u)
		b.ok(b.sync(fuseproto.OpFsync, ino, fh))
		want := make([]byte, ownEnd)
		copy(want, pattern(cutTo))
		copy(want[ownFrom:], pattern(ownEnd-ownFrom))
		if got := a.read(ino, a.open(ino).Fh, 0, 12288); !bytes.Equal(got, want) {
			t.Errorf("landed %v: node A reads %d bytes, not the cut file and the WRITE past it", landed, len(got))
		}
	}
}

// While another node keeps changing a file and a process here keeps asking its attributes, a READ past the stored size looks
// at the purge entry once and goes to the disks.
func TestAReadPastTheSizeEndsWhileAnotherNodeKeepsChangingTheFile(t *testing.T) {
	h, ino, fh := gapMount(t)
	h.ok(h.write(ino, fh, 4096, pattern(4096)))
	a := otherNode(h)
	askChmod(a, ino, 0)
	fh = h.open(ino).Fh
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Offset: 4096, Size: 4096})
	looks := 0
	for ; looks < 5 && len(h.chunks) == 0 && !h.replied(u); looks++ {
		look := h.reads
		h.reads = nil
		askChmod(a, ino, uint64(looks%2))
		h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
		for _, rd := range append(h.reads, look...) {
			h.answerRead(rd)
		}
		h.reads = nil
		h.serve()
	}
	if looks != 1 {
		t.Errorf("the READ looked at the purge entry %d times before it went to the disks, want once", looks)
	}
}

// Another node cuts the file while a READ looks at the purge entry, and this node takes the cut's attributes before it hears
// that there was none. The next READ looks again and shows none of the cut bytes.
func TestAReadAfterACutThatOvertookALookLooksAgain(t *testing.T) {
	b := newMount(t, Config{})
	ino, fh := b.create(meta.RootInode, "f")
	a := otherNode(b)
	a.appendClose(ino, 0, string(pattern(7760)))
	b.ok(b.write(ino, b.open(ino).Fh, ownFrom, pattern(ownEnd-ownFrom)))
	askChmod(a, ino, 0)
	fh2 := b.open(ino).Fh
	b.held = true
	u := b.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh2, Offset: 6968, Size: 4096})
	if len(b.reads) != 1 {
		t.Fatalf("the READ sent %d reads, want its look at the purge entry", len(b.reads))
	}
	look := b.reads[0]
	b.reads = nil
	none := b.scanNow(look)
	b.held = false
	a.resize(ino, cutTo)
	b.sizeAnswered(ino)
	b.m.ReadDone(&b.ctx, look.Token, none, &b.out)
	b.serve()
	b.ok(u)
	b.wantNoCutBytes("after the cut", ino, fh, cutTo)
}

// Another node cuts the file and a process here, which found it cut, writes past its end while the purge is pending. The write is
// answered only once the purge ran, and from then on its node reads it to its end, committed or not.
func TestAWriteMadeAfterACutIsReadToItsEnd(t *testing.T) {
	for _, writeBack := range []bool{false, true} {
		for _, synced := range []bool{false, true} {
			cfg := Config{}
			if writeBack {
				cfg = Config{Grants: granted(0, 1<<10), WriteBack: 1 << 20}
			}
			_, b, ino, _ := cutUnderAWrite(t, cfg, func(a, _ *mount, ino uint64) { a.resize(ino, cutTo) })
			fh := b.open(ino).Fh
			b.held = true
			u := b.write(ino, fh, cutTo, pattern(3000))
			for range 10 {
				b.step()
			}
			if b.replied(u) {
				t.Fatalf("writing back %v: a write past the cut was answered with the purge pending", writeBack)
			}
			polls := b.reads
			b.reads, b.held = nil, false
			b.purgeRuns(ino)
			for _, rd := range polls {
				b.answerRead(rd)
			}
			b.serve()
			b.ok(u)
			if synced {
				b.ok(b.sync(fuseproto.OpFsync, ino, fh))
			}
			askChmod(otherNode(b), ino, 0)
			if got := b.read(ino, b.open(ino).Fh, cutTo, 4096); !bytes.Equal(got, pattern(3000)) {
				t.Errorf("writing back %v, synced %v: the node reads %d bytes of the 3000 it wrote after the cut", writeBack, synced, len(got))
			}
		}
	}
}

// A READ looks at the purge entry, or fetches the attributes, and hears the answer once its session lease ran out: the session may
// be fenced and the file, unlinked meanwhile, freed. The READ is held. It fails if the session was fenced, and gives the node's
// own write to its end if it was not.
func TestAReadWhoseLookIsAnsweredPastItsLeaseIsHeld(t *testing.T) {
	for _, refetch := range []bool{false, true} {
		for _, fenced := range []bool{false, true} {
			h, ino, fh := gapMount(t)
			h.ok(h.write(ino, fh, 4096, pattern(4096)))
			a := otherNode(h)
			a.ok(a.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")}))
			h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}))
			h.m.node(ino).refetch = refetch
			h.held = true
			u := h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Offset: 4096, Size: 4096})
			if len(h.reads) != 1 {
				t.Fatalf("refetching %v: the READ sent %d reads, want one", refetch, len(h.reads))
			}
			look := h.reads[0]
			h.reads = nil
			kvs := h.scanNow(look)
			if fenced {
				f, at := meta.FS{Volume: vol}, h.attr(ino)
				if err := f.Free(ino, &at, nil); err != nil {
					t.Fatal(err)
				}
				h.apply(&f.Txn)
				kvs = h.scanNow(look)
			}
			h.m.left = 0
			h.m.ReadDone(&h.ctx, look.Token, kvs, &h.out)
			h.serve()
			if h.replied(u) {
				t.Fatalf("refetching %v, fenced %v: the READ was answered past the lease", refetch, fenced)
			}
			h.held = false
			h.m.left = meta.SessionLease
			if fenced {
				h.m.cfg.Session++
			}
			h.m.Leased(&h.ctx, &h.out)
			h.serve()
			h.settle()
			if fenced {
				h.errno(u, EIO)
			} else if got := h.ok(u); !bytes.Equal(got, pattern(4096)) {
				t.Errorf("refetching %v: once the lease ran again the READ gives %d bytes of the 4096 the node wrote", refetch, len(got))
			}
		}
	}
}
