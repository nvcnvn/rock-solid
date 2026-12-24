package fsclient

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// upToLook steps h until its call has a look out, and returns it; false when the call sent none.
func upToLook(h *mount) (ChunkCall, bool) {
	for len(h.chunks) == 0 && h.step() {
	}
	if len(h.chunks) == 0 || !h.chunks[0].Read {
		return ChunkCall{}, false
	}
	c := h.chunks[0]
	h.chunks = h.chunks[1:]
	return c, true
}

// Another node writes past the end, dies and has the file cut to nothing under each look of a call, laps times. The
// call starts again each time, each lap paid for by a cut of another node's, and ends once the cuts do.
func TestReviewASettleStartedAgainEndsOnceTheCutsDo(t *testing.T) {
	const laps = 50
	for _, c := range gapCalls {
		t.Run(c.name, func(t *testing.T) {
			h, ino, fh := gapMount(t)
			h.deadWrite(ino, 8192)
			h.held, h.heldLooks = true, true
			u := c.call(h, ino, fh)
			looks := 0
			for range laps {
				look, ok := upToLook(h)
				if !ok {
					break
				}
				looks++
				other := otherNode(h)
				other.held, other.heldLooks = false, false
				other.resize(ino, 0)
				h.m.node(ino).refetch = true
				h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
				for len(h.reads) > 0 {
					h.step()
				}
				h.answerChunk(look)
				h.serve()
				h.purgeNow(ino)
				other.resize(ino, 4096)
				other.deadWrite(ino, 8192)
			}
			h.held, h.heldLooks = false, false
			for h.step() {
			}
			t.Logf("%d looks", looks)
			h.ok(u)
			h.ok(h.sync(fuseproto.OpFsync, ino, fh))
			h.allZero(t, ino, fh, 8192, 4096, "the gap")
			if len(h.m.ops) != 0 {
				t.Fatalf("%d calls are left", len(h.m.ops))
			}
		})
	}
}

// A truncate up or an fallocate reads no attributes beside its look: another call of the node, whose GETATTR answers
// under it, brings the cut's.
func TestReviewACallWhoseNodeReadTheCutBesideItsLookStartsAgain(t *testing.T) {
	for _, c := range gapCalls {
		t.Run(c.name, func(t *testing.T) {
			h, ino, fh := gapMount(t)
			h.deadWrite(ino, 8192)
			h.held, h.heldLooks = true, true
			u := c.call(h, ino, fh)
			look, ok := upToLook(h)
			if !ok {
				t.Fatal("no look")
			}
			other := otherNode(h)
			other.held, other.heldLooks = false, false
			other.resize(ino, 0)
			n := h.m.node(ino)
			n.refetch = true
			h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
			for len(h.reads) > 0 {
				h.step()
			}
			t.Logf("the node holds size %d, alloc_end %d", n.attr.Size, n.attr.AllocEnd)
			held := n.attr
			h.txns = nil
			h.answerChunk(look)
			h.serve()
			h.purgeNow(ino)
			h.held, h.heldLooks = false, false
			for h.step() {
			}
			for _, x := range h.txns {
				for _, op := range x.Ops {
					var k meta.Key
					if op.Kind == meta.OpPut && meta.DecodeKey(op.Key, &k) == nil && k.Tag == meta.SlotPurge {
						if p, err := meta.DecodePurge(op.Value); err != nil || p.Count() == 0 {
							t.Errorf("held %+v: put the entry %+v, %v", held, p, err)
						}
					}
				}
			}
			h.ok(u)
			h.ok(h.sync(fuseproto.OpFsync, ino, fh))
			h.allZero(t, ino, fh, 0, 16384, "a file cut and grown")
		})
	}
}

// A write in a chunk of its own, whose data waits in a buffer, keeps its bytes over the start again, and the pool and
// the volume's count get back what it held.
func TestReviewAWriteStartedAgainKeepsItsBytes(t *testing.T) {
	h, ino, fh := gapMount(t)
	h.m.cfg.Size = 1 << 30
	h.deadWrite(ino, 8192)
	h.held, h.heldLooks = true, true
	u := h.write(ino, fh, core.ChunkSize-300, pattern(200))
	look, ok := upToLook(h)
	if !ok {
		t.Fatal("no look")
	}
	h.answerChunk(look)
	h.serve()
	other := otherNode(h)
	other.held, other.heldLooks = false, false
	other.resize(ino, 0)
	h.purgeNow(ino)
	h.held, h.heldLooks = false, false
	for h.step() {
	}
	h.ok(u)
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	if got := h.read(ino, fh, core.ChunkSize-300, 200); !bytes.Equal(got, pattern(200)) {
		t.Fatalf("read %d other bytes", len(got))
	}
	if h.m.node(ino).busy != nil || len(h.m.ops) != 0 {
		t.Fatal("the write left its lock or its op")
	}
	t.Logf("the volume counts %d bytes grown", h.m.use.grown)
}
