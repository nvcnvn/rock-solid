package fsclient

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// keptPast is a mount whose file of 4096 synced bytes has 8192 more in a kept buffer, and another node with the file open.
func keptPast(t *testing.T) (h, other *mount, ino, fh uint64) {
	h = newMount(t, keptConfig(t))
	ino, fh = h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(4096)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.ok(h.write(ino, fh, 4096, bytes.Repeat([]byte{0xee}, 8192)))
	other = otherNode(h)
	h.peers = []*mount{h, other}
	other.peers = h.peers
	other.open(ino)
	return h, other, ino, fh
}

// A node's own truncate or fallocate ends its claim on the size, in the entry too: state in, a kept write past the size; events, a call
// of the node's that sets the size, another node's cut to 1000 and a crash, in either order; state out, the successor shows 1000
// bytes with the drain still to come, and an fsync of a write inside them leaves the file so.
func TestASuccessorShowsALowerCutAfterItsNodesOwnTruncate(t *testing.T) {
	for _, to := range []uint64{6000, 12288, 20000} {
		for _, falloc := range []bool{false, true} {
			for _, cutFirst := range []bool{false, true} {
				if falloc && to <= 12288 {
					continue // It stores no size.
				}
				h, other, ino, fh := keptPast(t)
				if falloc {
					h.ok(h.fallocate(ino, fh, 0, to, 0))
				} else {
					h.resize(ino, to)
				}
				if e := h.m.nodes[ino].entry; e.Index != 0 {
					t.Errorf("size set to %d, fallocate %t: the entry still claims %+v", to, falloc, e)
				}
				h.purgeNow(ino)
				if cutFirst {
					other.resize(ino, 1000)
				}
				h.keptSuccessor(true)
				if !cutFirst {
					other.resize(ino, 1000)
				}
				h.open(ino)
				if s := h.sizeAnswered(ino); s != 1000 {
					t.Errorf("size set to %d, fallocate %t, cut first %t: the successor shows %d bytes, not the 1000 the file was cut to", to, falloc, cutFirst, s)
				}
				h.purgeRuns(ino)
				h.ok(h.write(ino, fh, 500, pattern(100)))
				h.ok(h.sync(fuseproto.OpFsync, ino, fh))
				if s := h.attr(ino).Size; s != 1000 {
					t.Errorf("size set to %d, fallocate %t, cut first %t: an fsync makes the file %d bytes", to, falloc, cutFirst, s)
				}
			}
		}
	}
}

// So does its commit, when the node wrote on beside it: state in, a kept write past the size; events, an fsync's commit, a write
// inside the size answered before the commit is, another node's cut to 1000 and a crash; state out, the successor shows
// 1000 bytes, not the size the commit stored.
func TestASuccessorShowsALowerCutAfterItsNodesOwnCommit(t *testing.T) {
	h, other, ino, fh := keptPast(t)
	h.held = true
	u := h.sync(fuseproto.OpFsync, ino, fh)
	h.landChunks()
	h.settleToTxn()
	txn := h.takeSent()
	if len(txn) != 1 {
		t.Fatalf("%d Txns in hand of the fsync", len(txn))
	}
	w := h.write(ino, fh, 3800, pattern(100))
	h.landChunks()
	h.ok(w)
	h.answerTxn(txn[0])
	h.serve()
	h.ok(u)
	h.held = false
	if e := h.m.nodes[ino].entry; e.Index != 0 {
		t.Errorf("every write is inside the size the commit stored; the entry claims %+v", e)
	}
	other.resize(ino, 1000)
	h.keptSuccessor(true)
	h.open(ino)
	if s := h.sizeAnswered(ino); s != 1000 {
		t.Errorf("the successor shows %d bytes, not the 1000 the file was cut to", s)
	}
}

// A write that syncs is answered once its commit is, so until then nobody can lose it: state in, a file of 4096 synced bytes and a
// synced write past them on the disks; events, a crash before the commit's answer and the end of the session; state out, no loss is told.
func TestASyncedWriteNobodyWasAnsweredForIsNoKeptLoss(t *testing.T) {
	h := newMount(t, keptConfig(t))
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(4096)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.held = true
	u := h.send(dsyncReq(ino, fh, 4096, pattern(100), 0))
	h.landChunks()
	if n := h.m.nodes[ino]; n.written != 4196 || h.replied(u) {
		t.Fatalf("the node counts writes up to %d, the synced one answered %t", n.written, h.replied(u))
	}
	h.held = false
	h.takeOver(h.m.cfg.Kept.(*area).stateNow(), 9)
	if ls := h.m.Unreported(nil); h.m.lostFiles != 0 || len(ls) != 0 {
		t.Errorf("a loss is told of a write nobody was answered for: %+v, %+v", h.m.losses, ls)
	}
}

// Another node's truncate cuts a kept write past it: state in, a kept write past the size; events, the cut, a crash before or after the
// drain's answer, the drain and the purge; state out, no read shows a byte of the write past the cut, before the drain
// or after, nothing is told as lost, and an fsync leaves the size as cut.
func TestAKeptWritePastAnotherNodesCutIsCutToo(t *testing.T) {
	for _, drained := range []bool{false, true} {
		h, other, ino, fh := keptPast(t)
		other.resize(ino, 1000)
		if drained {
			h.m.Drain(&h.ctx, h.ask(ino), &h.out)
			h.serve()
		}
		h.keptSuccessor(true)
		if got := h.read(ino, fh, 0, 16384); !bytes.Equal(got, pattern(4096)[:1000]) {
			t.Errorf("drained before the crash %t: a read shows %d bytes, not the 1000 left", drained, len(got))
		}
		h.purgeRuns(ino)
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		if a := h.attr(ino); a.Size != 1000 || h.m.nodes[ino].entry.Index != 0 {
			t.Errorf("drained before the crash %t: the file is %d bytes after an fsync, its entry %+v", drained, a.Size, h.m.nodes[ino].entry)
		}
		if got := h.read(ino, fh, 0, 16384); !bytes.Equal(got, pattern(4096)[:1000]) {
			t.Errorf("drained before the crash %t: the file reads as %d bytes", drained, len(got))
		}
	}
}

// Another node's settle cuts no kept write: state in, a kept write past the size; events, the other node's call that settles the gap below it,
// a crash before or after the drain's answer, then the purge; state out, the answer marks the end of the kept write, the entry
// stands until its bytes and size are stored, and the file holds both.
func TestAKeptWriteOutlivesAnotherNodesSettle(t *testing.T) {
	for _, drained := range []bool{false, true} {
		h, other, ino, fh := keptPast(t)
		h.deadWrite(ino, 16384)
		h.held, other.held, h.peers, other.peers = true, true, nil, nil
		u := other.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 24576}})
		for i := 0; i < 50 && other.step(); i++ {
		}
		if p, ok := h.purgeOf(ino); !ok || !p.Settles {
			t.Fatalf("the other node's call left the entry %+v, %t, want a settle's", p, ok)
		}
		h.held, other.held = false, false
		mark := func() uint64 {
			h.regs = nil
			h.held = true
			h.m.Drain(&h.ctx, h.ask(ino), &h.out)
			h.serve()
			for i := 0; i < 50 && len(h.regs) == 0 && h.step(); i++ {
			}
			if len(h.regs) != 1 {
				t.Fatalf("the drain was answered by %+v", h.regs)
			}
			m := h.regs[0].Mark
			if e := h.m.nodes[ino].entry; e.End != 12288 {
				t.Errorf("drained before the crash %t: as the answer goes out the entry is %+v", drained, e)
			}
			h.settle()
			h.held = false
			return m
		}
		if drained {
			if m := mark(); m != 12288 {
				t.Errorf("the drain before the crash is answered with the end %d, not 12288", m)
			}
		}
		if h.m.nodes[ino].entry.End != 12288 {
			t.Errorf("drained before the crash %t: the entry is %+v, whose end is to be 12288", drained, h.m.nodes[ino].entry)
		}
		h.keptSuccessor(true)
		if m := mark(); m != 12288 {
			t.Errorf("drained before the crash %t: the successor's answer marks %d, not 12288", drained, m)
		}
		if b := h.data[ino]; len(b) > 12288 {
			clear(b[12288:])
		}
		h.purgeEnds(ino)
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		if s := h.attr(ino).Size; s != 12288 {
			t.Errorf("drained before the crash %t: the file is %d bytes after an fsync, not 12288", drained, s)
		}
		for other.pollOnce() {
		}
		other.finish()
		other.ok(u)
		if got := h.read(ino, fh, 4096, 8192); !bytes.Equal(got, bytes.Repeat([]byte{0xee}, 8192)) {
			t.Errorf("drained before the crash %t: the kept write reads as %d other bytes", drained, len(got))
		}
	}
}
