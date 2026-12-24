package fsclient

import (
	"bytes"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// stepOnce answers the oldest chunk call h holds, else its oldest Read that is no poll, else its oldest Txn; false with none.
func (h *mount) stepOnce() bool {
	if len(h.chunks) > 0 {
		c := h.chunks[0]
		h.chunks = h.chunks[1:]
		h.answerChunk(c)
	} else if i := slices.IndexFunc(h.reads, func(rd Read) bool { return !rd.Poll }); i >= 0 {
		rd := h.reads[i]
		h.reads = slices.Delete(h.reads, i, i+1)
		h.answerRead(rd)
	} else if len(h.sent) > 0 {
		s := h.sent[0]
		h.sent = h.sent[1:]
		h.answerTxn(s)
	} else {
		return false
	}
	h.serve()
	return true
}

// A synced WRITE past the end of a file, over a write of its node no call has committed, and a truncate of that node's or of
// another's, which comes at each step of it. Both return, and leave what one of the two orders of the calls gives, the one
// that the program saw if one call returned before the other began: a cut after the write is the file's size, and a write
// after the cut ends the file and has zeros before it. Both nodes show that size to a program that opens the file, and
// the daemon then dies owing nothing.
func TestATruncateAtEachStepOfASyncedWriteLeavesAnOrderOfTheTwo(t *testing.T) {
	const synced, old, cut, off, end = 6000, 8192, 5000, 9000, 9100
	for _, own := range []bool{false, true} {
		for _, wb := range []int{0, 1 << 20} {
			orders := map[uint64]bool{}
			for at, done := 0, false; !done; at++ {
				name := fmt.Sprintf("own %t, writing back %t, after step %d", own, wb > 0, at)
				h := newMount(t, Config{Grants: granted(0, 8), WriteBack: wb})
				ino, fh := h.create(meta.RootInode, "f")
				h.ok(h.write(ino, fh, 0, pattern(synced)))
				h.ok(h.datasync(ino, fh))
				other := otherNode(h)
				h.peers = []*mount{h, other}
				other.entry(other.lookup(meta.RootInode, "f"))
				ofh := other.open(ino).Fh
				h.ok(h.write(ino, fh, synced, pattern(old)[synced:]))
				data := bytes.Repeat([]byte{0xee}, end-off)

				h.held = true
				u := h.dsyncWrite(ino, fh, off, data)
				for range at {
					h.stepOnce()
				}
				if done = h.replied(u); done && h.attr(ino).Size != end {
					t.Fatalf("%s: the write is answered, and the file has %d bytes", name, h.attr(ino).Size)
				}
				var c uint64
				if own {
					c = h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: cut}})
				} else {
					other.resize(ino, cut)
				}
				for i := 0; i < 20 && h.m.Pending() > 0; i++ {
					for h.stepOnce() {
					}
					if _, ok := h.purgeOf(ino); ok {
						other.m.Drain(&other.ctx, h.ask(ino), &other.out)
						other.serve()
						h.m.Drain(&h.ctx, h.ask(ino), &h.out)
						h.serve()
						for h.stepOnce() {
						}
						h.purgeNow(ino)
					}
					h.pollOnce()
				}
				if h.m.Pending() > 0 {
					t.Fatalf("%s: %d requests stuck", name, h.m.Pending())
				}
				h.held = false
				h.ok(u)
				if own {
					h.ok(c)
				}
				size := h.attr(ino).Size
				orders[size] = true
				if size != cut && size != end || done && size != cut || at == 0 && !own && size != end {
					t.Fatalf("%s: the file has %d bytes, the write answered before the cut: %t", name, size, done)
				}
				want := append(slices.Clone(pattern(old)[:cut]), make([]byte, end-cut)...)
				if size == end {
					copy(want[off:], data)
				}
				h.open(ino)
				other.open(ino)
				if a, b := h.sizeAnswered(ino), other.sizeAnswered(ino); a != size || b != size {
					t.Errorf("%s: the nodes show sizes %d and %d, and the file has %d", name, a, b, size)
				}
				h.crash()
				h.ok(h.datasync(ino, fh))
				if _, ok := h.purgeOf(ino); ok {
					h.purgeRuns(ino)
				}
				other.resize(ino, end)
				if got := other.read(ino, ofh, 0, end); !bytes.Equal(got, want) {
					i := 0
					for i < len(got) && got[i] == want[i] {
						i++
					}
					t.Errorf("%s: of the %d bytes of the file, read as %d, the one at %d is not what an order of the two leaves", name, size, len(got), i)
				}
			}
			if !orders[cut] || !own && !orders[end] {
				t.Errorf("own %t, writing back %t: the steps gave the orders that leave %v alone", own, wb > 0, orders)
			}
		}
	}
}

// A node's own truncate ends its claim on the size, also for what a crash takes: once another node cut the file lower, a daemon
// that dies with a synced WRITE unanswered lost nothing a program was told of. The WRITE sent again, and an fsync, succeed.
func TestACrashDuringASyncedWriteAfterTheNodesOwnTruncateLosesNothing(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(100)))
	h.ok(h.datasync(ino, fh))
	other := otherNode(h)
	h.peers = []*mount{h, other}
	other.entry(other.lookup(meta.RootInode, "f"))
	other.open(ino)
	h.ok(h.write(ino, fh, 100, pattern(180)))
	h.resize(ino, 250)
	other.resize(ino, 100)
	h.held = true
	r := dsyncReq(ino, fh, 200, pattern(40), 0)
	r.Unique = h.send(r)
	for h.m.node(ino).written != 240 && h.stepOnce() {
	}
	// Its commit is lost with the daemon, which learns of the other's cut before it dies.
	h.sent = nil
	stat := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
	for h.stepOnce() {
	}
	h.ok(stat)
	if n := h.m.node(ino); h.replied(r.Unique) || n.written != 240 || n.attr.Size != 100 {
		t.Fatalf("the WRITE is answered: %t, the node wrote to %d and knows a file of %d bytes", h.replied(r.Unique), n.written, n.attr.Size)
	}
	h.held = false
	h.crash()
	for _, m := range h.peers {
		m.m.Drain(&m.ctx, h.ask(ino), &m.out)
		m.serve()
	}
	h.purgeNow(ino)
	h.ok(h.resend(r))
	h.ok(h.datasync(ino, fh))
	if size := h.attr(ino).Size; size != 240 {
		t.Errorf("the file has %d bytes after the WRITE to 240 was sent again", size)
	}
}
