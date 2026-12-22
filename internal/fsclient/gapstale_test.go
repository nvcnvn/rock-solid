package fsclient

import (
	"math/rand/v2"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

func (h *mount) resize(ino, size uint64) {
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: size}}))
}

// deadWrite has a third client, of a session of its own, write 4096 bytes at off and die.
func (h *mount) deadWrite(ino, off uint64) {
	dead := otherNode(h)
	dead.m.cfg.Session = 9
	dead.ok(dead.write(ino, dead.open(ino).Fh, off, pattern(4096)))
}

// A client wrote in a chunk that the allocation gained after the node read the file's attributes, and
// died: past the allocation's old end, or in what was its hole. The node writes past that chunk, in
// one the allocation it holds lacks, whose raise then fails its check, or in one it has, where
// nothing but the look would read the attributes again, with a chunk to look at before it or none.
// Its look covers the dead client's chunk each time. One that looks at what the node held alone shows
// its bytes (neg-look-held), and one that reads no attributes does where no raise checks them
// (neg-look-unread).
func TestALookCoversWhatTheAllocationGained(t *testing.T) {
	for _, c := range []struct {
		name     string
		dead, at uint64
		size     uint64
		hole     bool
	}{
		{"past the end", core.ChunkSize, 2 * core.ChunkSize, 4096, false},
		{"in the hole", 2 * core.ChunkSize, 5*core.ChunkSize + 8192, 4096, true},
		{"in the hole, no chunk held before it", 2 * core.ChunkSize, 5 * core.ChunkSize, core.ChunkSize, true},
	} {
		for _, p := range []plants{{}, {lookOnce: true}, {lookUnread: true}} {
			h, ino, fh := gapMount(t)
			h.m.plant = p
			if c.size > 4096 {
				h.ok(h.write(ino, fh, 4096, pattern(int(c.size-4096))))
				h.ok(h.sync(fuseproto.OpFsync, ino, fh))
			}
			if c.hole {
				zeros := otherNode(h)
				zeros.ok(zeros.write(ino, zeros.open(ino).Fh, 5*core.ChunkSize, make([]byte, 4096)))
				h.m.node(ino).attr = h.attr(ino)
			}
			h.deadWrite(ino, c.dead)
			h.ok(h.write(ino, fh, c.at, pattern(4096)))
			h.ok(h.sync(fuseproto.OpFsync, ino, fh))
			shows := lastSet(h.read(ino, fh, c.dead, 4096)) > 0
			if want := p.lookOnce || p.lookUnread && c.hole; shows != want {
				t.Errorf("%s, planted once %v, unread %v: the dead client's bytes show: %v", c.name, p.lookOnce, p.lookUnread, shows)
			}
		}
	}
}

// A look stops at a byte another live node committed past the size this one holds. The attributes it
// read beside it explain that byte, but not what a dead client left further on, which the look had
// not reached: it goes on from the new size.
func TestALookGoesOnPastBytesItsAttributesExplain(t *testing.T) {
	h, ino, fh := gapMount(t)
	at := uint64(2*core.ChunkSize + 512<<10)
	h.deadWrite(ino, at)
	h.m.node(ino).attr = h.attr(ino)
	live := otherNode(h)
	h.peers = append(h.peers, live)
	live.peers = h.peers
	lfh := live.open(ino).Fh
	live.ok(live.write(ino, lfh, 8192, pattern(4096)))
	live.ok(live.sync(fuseproto.OpFsync, ino, lfh))
	h.ok(h.write(ino, fh, at+512<<10, pattern(4096)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.allZero(t, ino, fh, at, 4096, "a dead client's bytes past a live one's")
}

// The session lease lapsed and ran again while a look was out: the attributes read beside it may be
// from before the lapse, and those the node holds are older still. The write reads them again before
// it trusts any.
func TestALookAcrossALeaseLapseReadsTheAttributesAgain(t *testing.T) {
	h, ino, fh := gapMount(t)
	zeros := otherNode(h)
	zeros.ok(zeros.write(ino, zeros.open(ino).Fh, 5*core.ChunkSize, make([]byte, 4096)))
	h.m.node(ino).attr = h.attr(ino)
	h.deadWrite(ino, 2*core.ChunkSize)
	h.held, h.heldLooks = true, true
	w := h.write(ino, fh, 5*core.ChunkSize+8192, pattern(4096))
	h.m.Leased(&h.ctx, &h.out)
	h.serve()
	for h.step() {
	}
	h.held, h.heldLooks = false, false
	h.ok(w)
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.allZero(t, ino, fh, 2*core.ChunkSize, 4096, "a dead client's bytes")
}

// A write past a gap reads the file's attributes in the same round trip as the gap.
func TestALookReadsTheAttributesInItsOwnRoundTrip(t *testing.T) {
	h, ino, fh := gapMount(t)
	h.held, h.heldLooks = true, true
	w := h.write(ino, fh, 12288, pattern(4096))
	if len(h.chunks) != 1 || !h.chunks[0].Read || len(h.reads) != 1 || len(h.sent) != 0 {
		t.Fatalf("a write past a gap sent chunk calls %+v, %d reads and %d Txns, want its look and one read", h.chunks, len(h.reads), len(h.sent))
	}
	look := h.chunks[0]
	h.chunks = nil
	h.answerChunk(look)
	h.serve()
	if len(h.chunks) != 0 {
		t.Fatal("the write went on before its attributes were read")
	}
	h.step()
	if len(h.chunks) != 1 || h.chunks[0].Read || len(h.reads)+len(h.sent) != 0 {
		t.Fatalf("after the look, chunk calls %+v, %d reads and %d Txns, want the write alone", h.chunks, len(h.reads), len(h.sent))
	}
	h.held = false
	h.answerChunk(h.chunks[0])
	h.serve()
	h.ok(w)
}

// unseen finds the byte that a walk of the gap's chunks one by one does.
func TestUnseenIsTheFirstChunkNotLookedAt(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	alloc := func() meta.Attr {
		a := meta.Attr{AllocEnd: r.Uint64N(9)}
		if lo, hi := r.Uint64N(9), r.Uint64N(9); lo < hi && hi <= a.AllocEnd {
			a.HoleLo, a.HoleHi = lo, hi
		}
		return a
	}
	const half = core.ChunkSize / 2
	for range 100_000 {
		was, now, from, at := alloc(), alloc(), half*r.Uint64N(18), half*r.Uint64N(18)
		l := look{end: half * r.Uint64N(20), seen: was.Allocated(from)}
		p := now.Allocated(at)
		want := l.end
		for b := at; b < l.end; b = (b/core.ChunkSize + 1) * core.ChunkSize {
			c := b / core.ChunkSize
			if now.Holds(c, c) && !(b >= from && was.Holds(c, c)) {
				want = b
				break
			}
		}
		if got := l.unseen(&p, at); got != max(want, min(at, l.end)) {
			t.Fatalf("looked at %+v from byte %d, to look at %+v from byte %d to %d: byte %d, want %d", was, from, now, at, l.end, got, want)
		}
	}
}

// sparse is a file of 10 chunks by its size with one allocated, open at h and at b, that h then cut
// to 5, which frees no chunk, so b was asked nothing and holds the old size; a third client wrote in
// chunk 7 and died.
func sparse(t *testing.T) (h, b *mount, ino, fh, bfh uint64) {
	h, ino, fh = gapMount(t)
	h.resize(ino, 10*core.ChunkSize)
	b = otherNode(h)
	h.peers = append(h.peers, b)
	b.peers = h.peers
	bfh = b.open(ino).Fh
	b.read(ino, bfh, 0, 4096)
	h.resize(ino, 5*core.ChunkSize)
	h.deadWrite(ino, 7*core.ChunkSize)
	return h, b, ino, fh, bfh
}

// The mark a node answers a settle with leaves out the size it holds, which may be older than a
// truncate that freed nothing. One that counts it spares the dead client's bytes
// (neg-mark-held-size).
func TestASettleIsNotSparedByAStaleLargerSize(t *testing.T) {
	for _, planted := range []bool{false, true} {
		h, b, ino, fh, _ := sparse(t)
		b.m.plant.markHeld = planted
		h.resize(ino, 10*core.ChunkSize)
		if shows := lastSet(h.read(ino, fh, 7*core.ChunkSize, 4096)) > 0; shows != planted {
			t.Fatalf("planted %v: a dead client's bytes below another node's stale size show: %v", planted, shows)
		}
	}
}

// A write below a size the node holds that such a truncate has since lowered leaves no gap by what the
// node knows, but no chunk the allocation held lay past the new size, so the write raises it, and the
// raise's check has the node read the size again and look.
func TestAWriteBelowAStaleLargerSizeLooks(t *testing.T) {
	_, b, ino, _, bfh := sparse(t)
	b.ok(b.write(ino, bfh, 9*core.ChunkSize, pattern(4096)))
	b.ok(b.sync(fuseproto.OpFsync, ino, bfh))
	b.allZero(t, ino, bfh, 7*core.ChunkSize, 4096, "a dead client's bytes below the size the node held")
}

// B wrote past the size A then sets, over bytes of B's own that A finds in its gap and settles. B's
// drain keeps its writes, so its fsync commits them. One that drops them as a truncate's does leaves
// the file at A's size (neg-settle-cuts-claims).
func TestASettlesDrainKeepsTheWritesPastTheSize(t *testing.T) {
	for _, planted := range []bool{false, true} {
		h, ino, _ := gapMount(t)
		b := otherNode(h)
		b.m.plant.settleCuts = planted
		h.peers = append(h.peers, b)
		bfh := b.open(ino).Fh
		b.ok(b.write(ino, bfh, 4096, pattern(8192)))
		h.resize(ino, 8192)
		b.ok(b.sync(fuseproto.OpFsync, ino, bfh))
		if kept := h.attr(ino).Size == 12288; kept == planted {
			t.Fatalf("planted %v: the size after B's fsync is %d, want 12288", planted, h.attr(ino).Size)
		}
	}
}

// The node that settles a file holds its other writes past the size too until the settle's entry is
// gone, once it answered its own drain: one it acknowledged past that mark the purge would zero.
func TestTheSettlersOwnAppendWaitsForItsSettle(t *testing.T) {
	h, ino, fh := gapMount(t)
	dead := otherNode(h)
	dead.ok(dead.write(ino, dead.open(ino).Fh, 8192, pattern(4096)))
	h.peers = nil
	h.held = true
	h.write(ino, fh, 12288, pattern(4096))
	for len(h.sent) == 0 && h.step() {
	}
	if len(h.sent) != 1 {
		t.Fatalf("the write sent %d Txns, want its settle", len(h.sent))
	}
	h.step()
	h.regs = nil
	h.m.Drain(&h.ctx, &meta.DrainAsk{Term: 1, ID: 1, Volume: vol, Inode: ino}, &h.out)
	h.serve()
	for i := 0; i < 5 && h.step(); i++ {
	}
	if len(h.regs) != 1 || h.regs[0].Mark > 4096 {
		t.Fatalf("the settler answered its drain with %+v", h.regs)
	}
	w := h.write(ino, fh, 4096, pattern(4096))
	for i := 0; i < 5 && h.step(); i++ {
	}
	if h.replied(w) || len(h.chunks) != 0 {
		t.Fatal("the settler wrote past the mark it answered while its settle was pending")
	}
}

// A look whose read fails tells nothing of the gap, so the call fails, and neither writes nor raises
// the size.
func TestALookWhoseReadFailsFailsItsCall(t *testing.T) {
	h, ino, _ := gapMount(t)
	h.held, h.heldLooks = true, true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 16384}})
	for len(h.chunks) == 0 && h.step() {
	}
	if len(h.chunks) != 1 || !h.chunks[0].Read {
		t.Fatalf("a truncate up sent %+v, want its look", h.chunks)
	}
	look := h.chunks[0]
	h.chunks = nil
	h.m.ChunkDone(&h.ctx, &chunkstore.Completion{Token: look.Token, Off: look.Off, Len: look.N, Status: chunkstore.StatusUnfound}, &h.out)
	h.serve()
	h.held = false
	for h.step() {
	}
	h.errno(u, EIO)
	if a := h.attr(ino); a.Size != 4096 {
		t.Fatalf("size %d after a failed look", a.Size)
	}
	if h.m.node(ino).busy != nil {
		t.Fatal("the failed call still holds the file")
	}
}

// A write past a gap that the mount may buffer looks at the gap first too: the bytes a dead client
// left there read as zeros, before the flush and after it.
func TestABufferedWriteLooksAtItsGap(t *testing.T) {
	h := newMount(t, Config{Grants: granted(0, 1<<16), WriteBack: 4 << 20})
	h.peers = []*mount{h}
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(4096)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	dead := otherNode(h)
	dead.ok(dead.write(ino, dead.open(ino).Fh, 8192, pattern(4096)))
	h.ok(h.write(ino, fh, 12288, pattern(4096)))
	if n := h.m.node(ino); n.wb.base == n.wb.hi {
		t.Fatal("the write was not buffered")
	}
	h.allZero(t, ino, fh, 8192, 4096, "a dead client's bytes under a buffered write")
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.allZero(t, ino, fh, 8192, 4096, "a dead client's bytes after the flush")
}
