package fsclient

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// lookedNow holds calls for the test to answer, but answers the reads of a gap unless heldLooks,
// and reports whether it answered any.
func (h *mount) lookedNow(calls []ChunkCall) bool {
	looked := false
	for _, c := range calls {
		if w := h.m.waits[c.Token]; w.o != nil && w.o.look.busy && !h.heldLooks {
			looked = true
			h.answerChunk(c)
		} else {
			h.chunks = append(h.chunks, c)
		}
	}
	return looked
}

// punch is the purger's run of the truncate of ino under key, if one is pending: it zeroes the file
// from the entry's start and removes the entry.
func (h *mount) punch(ino uint64, key []byte) {
	for _, kv := range h.scanNow(Read{Start: key, End: append(bytes.Clone(key), 0), Limit: 1}) {
		e, err := meta.DecodePurge(kv.Value)
		if err != nil {
			h.t.Fatalf("%x: %v", kv.Value, err)
		}
		b := h.data[ino]
		clear(b[min(e.Start, uint64(len(b))):])
	}
	h.apply(&meta.Txn{Ops: []meta.Op{meta.Delete(key)}})
}

// runSettle is the purger's run of the settle under key, if one is pending: it drains each of h's
// peers, zeroes the file from the highest mark they answer and removes the entry.
func (h *mount) runSettle(key []byte) {
	kvs := h.scanNow(Read{Start: key, End: append(bytes.Clone(key), 0), Limit: 1})
	if len(kvs) > 0 && h.purger {
		var k meta.Key
		if err := meta.DecodeKey(key, &k); err != nil {
			h.t.Fatal(err)
		}
		mark := h.attr(k.ID).Size
		if n := h.m.nodes[k.ID]; n != nil {
			mark = max(mark, n.written)
		}
		b := h.data[k.ID]
		clear(b[min(mark, uint64(len(b))):])
		h.apply(&meta.Txn{Ops: []meta.Op{meta.Delete(key)}})
		return
	}
	if len(kvs) == 0 || h.peers == nil {
		return
	}
	e, err := meta.DecodePurge(kvs[0].Value)
	if err != nil {
		h.t.Fatalf("%x: %v", kvs[0].Value, err)
	}
	if !e.Settles {
		return
	}
	var k meta.Key
	if err := meta.DecodeKey(key, &k); err != nil {
		h.t.Fatal(err)
	}
	mark := e.Start
	for _, p := range h.peers {
		p.regs = nil
		p.m.Drain(&p.ctx, p.ask(k.ID), &p.out)
		p.serve()
		if len(p.regs) != 1 || p.regs[0].Reg != meta.RegDrained || p.regs[0].Drain != 1 {
			h.t.Fatalf("a mount answered its drain with %+v", p.regs)
		}
		mark = max(mark, p.regs[0].Mark)
	}
	b := h.data[k.ID]
	clear(b[min(mark, uint64(len(b))):min(e.End*core.ChunkSize, uint64(len(b)))])
	h.apply(&meta.Txn{Ops: []meta.Op{meta.Delete(key)}})
}

// raises are the calls that show bytes past the size of a file of 4096 bytes, up to 16384, writing
// only from 12288 on.
var raises = []struct {
	name string
	call func(h *mount, ino, fh uint64)
}{
	{"truncate up", func(h *mount, ino, fh uint64) {
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino,
			Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 16384}}))
	}},
	{"fallocate", func(h *mount, ino, fh uint64) { h.ok(h.fallocate(ino, fh, 0, 16384, 0)) }},
	{"write past a gap", func(h *mount, ino, fh uint64) { h.ok(h.write(ino, fh, 12288, pattern(4096))) }},
}

// gapMount is a mount with a file of 4096 bytes, fsynced and open.
func gapMount(t *testing.T) (h *mount, ino, fh uint64) {
	h = newMount(t, Config{})
	h.peers = []*mount{h}
	ino, fh = h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(4096)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	return h, ino, fh
}

// Another node, or this one before its daemon restarted, wrote 4096 bytes at 8192 and died before it
// committed its size. A raise of the size over them, or a write past them, shows zeros there, before
// the write's fsync too. The planted bug shows them (the purge model's neg-extend-unsettled).
func TestARaiseOverADeadClientsUncommittedBytesReadsZeros(t *testing.T) {
	for _, planted := range []bool{false, true} {
		for _, own := range []bool{false, true} {
			for _, c := range raises {
				h, ino, fh := gapMount(t)
				dead, dfh := h, fh
				if !own {
					dead = otherNode(h)
					dfh = dead.open(ino).Fh
				}
				dead.ok(dead.write(ino, dfh, 8192, pattern(4096)))
				if own {
					h.successor(h.m.Handles(nil), nil)
					fh = h.open(ino).Fh
					h.errno(h.sync(fuseproto.OpFsync, ino, fh), EIO)
				}
				h.m.plant.unsettled = planted
				c.call(h, ino, fh)
				zero := bytes.Equal(h.read(ino, fh, 4096, 8192), make([]byte, 8192))
				if zero == planted {
					t.Fatalf("%s, planted %v, this node's own bytes %v: the bytes nobody committed read as zeros: %v", c.name, planted, own, zero)
				}
				h.ok(h.sync(fuseproto.OpFsync, ino, fh))
				if a := h.attr(ino); a.Size != 16384 {
					t.Fatalf("%s: size %d", c.name, a.Size)
				}
			}
		}
	}
}

// B wrote 4096 bytes at 8192, acknowledged and not yet fsynced, when A raises the size over them
// or writes past them: B is live, so its bytes stay, and its fsync finds them.
func TestARaiseKeepsALiveClientsWriteInItsGap(t *testing.T) {
	for _, c := range raises {
		h, ino, fh := gapMount(t)
		b := otherNode(h)
		h.peers = append(h.peers, b)
		bfh := b.open(ino).Fh
		b.ok(b.write(ino, bfh, 8192, pattern(4096)))
		c.call(h, ino, fh)
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		b.ok(b.sync(fuseproto.OpFsync, ino, bfh))
		if got := b.read(ino, bfh, 8192, 4096); !bytes.Equal(got, pattern(4096)) {
			t.Fatalf("%s: the live client's acknowledged write is gone", c.name)
		}
	}
}

// A mount that answered a settle's drain writes nothing past the size until the settle's entry is
// gone, as its answer names the end of its writes, and keeps those it had.
func TestADrainedMountsMarkHoldsUntilTheSettleIsGone(t *testing.T) {
	h, ino, fh := gapMount(t)
	h.ok(h.write(ino, fh, 4096, pattern(4096)))
	h.peers = nil
	var f meta.FS
	f.Volume = vol
	stored := h.m.node(ino).attr
	if err := f.Settle(ino, &stored, h.now); err != nil {
		t.Fatal(err)
	}
	h.apply(&f.Txn)
	h.regs = nil
	h.m.Drain(&h.ctx, h.ask(ino), &h.out)
	h.serve()
	if len(h.regs) != 1 || h.regs[0].Mark != 8192 {
		t.Fatalf("a mount with writes acknowledged to byte 8192 answered %+v", h.regs)
	}
	h.held = true
	w := h.write(ino, fh, 8192, pattern(4096))
	for range 5 {
		h.step()
	}
	if h.replied(w) || len(h.chunks) != 0 {
		t.Fatal("the mount wrote past its mark while the settle was pending")
	}
	h.held = false
	key, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
	h.apply(&meta.Txn{Ops: []meta.Op{meta.Delete(key)}})
	for h.step() {
	}
	h.ok(w)
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	if got := h.read(ino, fh, 4096, 8192); !bytes.Equal(got, append(pattern(4096), pattern(4096)...)) {
		t.Fatal("the mount's writes on both sides of its mark are not whole")
	}
}

// A drain that comes while a write looks at its gap counts that write in its mark: answered before
// the write's bytes landed, it would let the settle's purge zero them once they are acknowledged.
func TestADrainBehindALookCountsTheWriteInItsMark(t *testing.T) {
	h, ino, fh := gapMount(t)
	h.held, h.heldLooks = true, true
	h.write(ino, fh, 12288, pattern(4096))
	if len(h.chunks) != 1 || !h.chunks[0].Read {
		t.Fatalf("a write past a gap sent %+v, want its look", h.chunks)
	}
	h.regs = nil
	h.m.Drain(&h.ctx, h.ask(ino), &h.out)
	h.serve()
	look := h.chunks[0]
	h.chunks = nil
	h.answerChunk(look)
	h.serve()
	h.step()
	if len(h.chunks) != 1 || h.chunks[0].Read || len(h.regs) != 0 {
		t.Fatalf("after the look, chunk calls %+v and drain answers %+v, want the write alone", h.chunks, h.regs)
	}
	h.held = false
	h.answerChunk(h.chunks[0])
	h.serve()
	if len(h.regs) != 1 || h.regs[0].Mark != 16384 {
		t.Fatalf("once the write to byte 16384 landed the mount answered %+v", h.regs)
	}
}

// Appends, one sent while the one before it is in flight, a rewrite and writes into a file sized
// before them leave no gap, so they read nothing.
func TestWritesWithNoGapLookAtNothing(t *testing.T) {
	h, ino, fh := gapMount(t)
	h.held, h.heldLooks = true, true
	for i := uint64(1); i < 4; i++ {
		h.write(ino, fh, i*4096, pattern(4096))
	}
	h.write(ino, fh, 0, pattern(4096))
	if len(h.chunks) != 4 || len(h.reads)+len(h.sent) != 0 || slices.ContainsFunc(h.chunks, func(c ChunkCall) bool { return c.Read }) {
		t.Fatalf("four writes with no gap sent %d chunk calls, %d reads and %d Txns", len(h.chunks), len(h.reads), len(h.sent))
	}
	h.held = false
	for h.step() {
	}
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 1 << 20}}))
	h.held = true
	h.write(ino, fh, 1<<19, pattern(4096))
	if len(h.chunks) != 1 || h.chunks[0].Read {
		t.Fatalf("a write into a file sized before it sent %+v", h.chunks)
	}
}

// A look over a gap of 40 chunks that do not exist asks at most lookChunks at once and one read of
// each, and one over a chunk that exists reads it to the gap's end and no further.
func TestALookAsksAWindowOfChunksAtOnce(t *testing.T) {
	h, ino, fh := gapMount(t)
	a := h.m.node(ino).attr
	b := a
	b.AllocEnd = 40
	var f meta.FS
	f.Volume = vol
	if err := f.Extend(ino, &a, &b); err != nil {
		t.Fatal(err)
	}
	h.apply(&f.Txn)
	h.held, h.heldLooks = true, true
	h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 39*core.ChunkSize + 100}})
	most, reads, last := 0, map[uint64]int{}, uint64(0)
	for len(h.reads)+len(h.chunks) > 0 {
		for len(h.reads) > 0 {
			h.step()
		}
		most = max(most, len(h.chunks))
		if len(h.chunks) == 0 {
			break
		}
		c := h.chunks[0]
		h.chunks = h.chunks[1:]
		if !c.Read {
			t.Fatalf("the look sent %+v", c)
		}
		reads[c.Off/core.ChunkSize]++
		last = max(last, c.Off+uint64(c.N))
		h.answerChunk(c)
		h.serve()
	}
	if most != lookChunks || len(reads) != 40 || reads[0] != 5 || reads[20] != 1 || last != 39*core.ChunkSize+100 {
		t.Fatalf("a look asked %d chunks at once, %d in all, %d reads of the one that exists and %d of another, to byte %d", most, len(reads), reads[0], reads[20], last)
	}
	_ = fh
}

// Another node settles the file and its purge ends between a mount's look and its own settle, whose
// Txn then fails its check: the mount looks again rather than fail its write.
func TestASettleThatLostToAnotherLooksAgain(t *testing.T) {
	h, ino, fh := gapMount(t)
	dead := otherNode(h)
	dead.ok(dead.write(ino, dead.open(ino).Fh, 8192, pattern(4096)))
	h.held = true
	w := h.write(ino, fh, 12288, pattern(4096))
	for len(h.sent) == 0 && h.step() {
	}
	if len(h.sent) != 1 || h.sent[0].Txn.Replay != nil {
		t.Fatalf("the write sent %d Txns, want its settle, under no replay ID", len(h.sent))
	}
	var f meta.FS
	f.Volume = vol
	a := h.m.node(ino).attr
	if err := f.Settle(ino, &a, h.now); err != nil {
		t.Fatal(err)
	}
	h.apply(&f.Txn)
	clear(h.data[ino][8192:])
	key, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
	h.apply(&meta.Txn{Ops: []meta.Op{meta.Delete(key)}})
	h.held = false
	for h.step() {
	}
	h.ok(w)
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	if got := h.read(ino, fh, 4096, 12288); !bytes.Equal(got, append(make([]byte, 8192), pattern(4096)...)) {
		t.Fatal("the file holds other bytes than the mount wrote")
	}
}

// A metadata restore brings a file back at the size it had at the export, its last chunk keeping what
// was written since (#361). A node that then sets a larger size reads zeros past the restored one.
func TestARaiseAfterAMetadataRestoreReadsZeros(t *testing.T) {
	h, ino, fh := gapMount(t)
	exported := h.m.node(ino).attr
	h.ok(h.write(ino, fh, 4096, pattern(4096)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	key, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino, Tag: meta.InodeAttr})
	h.apply(&meta.Txn{Ops: []meta.Op{meta.Put(key, meta.AppendAttr(nil, &exported))}})
	b := otherNode(h)
	b.peers = []*mount{b}
	b.ok(b.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 8192}}))
	b.allZero(t, ino, b.open(ino).Fh, 4096, 4096, "the bytes written after the export")
}

// A write still looking at its gap when the mount leaves its handle's session fails, and has nothing settled under the new
// session, whose files' owner has no open of it.
func TestALookAcrossASessionChangeSettlesNothing(t *testing.T) {
	h, ino, fh := gapMount(t)
	dead := otherNode(h)
	dead.ok(dead.write(ino, dead.open(ino).Fh, 8192, pattern(4096)))
	h.held, h.heldLooks = true, true
	w := h.write(ino, fh, 12288, pattern(4096))
	for len(h.chunks) == 0 && h.step() {
	}
	if len(h.chunks) != 1 || !h.chunks[0].Read {
		t.Fatalf("the write sent %+v, want its look", h.chunks)
	}
	h.m.SetSession(8, &h.out)
	for len(h.sent) == 0 && h.step() {
	}
	if len(h.sent) != 0 {
		t.Fatalf("the write sent %d Txns under the new session", len(h.sent))
	}
	h.held = false
	for h.step() {
	}
	h.errno(w, EIO)
}

// A write whose settle went in, and that waits behind the drain of it as the mount leaves its handle's session, fails and
// raises no allocation under the new session, whose files' owner has no open of it.
func TestASettleAcrossASessionChangeRaisesNothing(t *testing.T) {
	h, ino, fh := gapMount(t)
	dead := otherNode(h)
	dead.ok(dead.write(ino, dead.open(ino).Fh, 8192, pattern(4096)))
	h.held, h.heldLooks = true, true
	w := h.write(ino, fh, core.ChunkSize, pattern(4096))
	for (len(h.reads) == 0 || h.reads[0].Drain == 0) && h.step() {
	}
	if len(h.reads) != 1 || h.reads[0].Drain == 0 {
		t.Fatalf("the mount waits for %+v, want the answer to its drain", h.reads)
	}
	h.m.SetSession(8, &h.out)
	h.serve()
	h.txns = nil
	for h.step() {
	}
	h.errno(w, EIO)
	if len(h.txns) != 0 {
		t.Errorf("the write sent %d Txns under the new session, and alloc_end is %d", len(h.txns), h.attr(ino).AllocEnd)
	}
}
