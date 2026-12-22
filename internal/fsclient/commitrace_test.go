package fsclient

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A write acknowledged while another process's commit of the file is in flight, and sent before
// the last write that commit counts, is still committed by its own process's close: a node that
// read the bytes before it stored them drops them at its next open.
func TestAWriteAckedWhileACommitIsInFlightIsCommittedByItsOwnClose(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 8192)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	fh2 := h.open(ino).Fh
	other := otherNode(h)
	other.entry(other.lookup(meta.RootInode, "f"))

	// Process 2's write is sent first and stored last; process 1 writes elsewhere and closes.
	h.held = true
	w2 := h.write(ino, fh2, 4096, words(3, 4096, 4096))
	slow := h.chunks
	h.chunks = nil
	w1 := h.write(ino, fh, 0, words(2, 0, 4096))
	h.answerChunk(h.chunks[0])
	h.serve()
	h.ok(w1)
	c1 := h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh})
	commit := h.sent[0]
	r := h.apply(commit.Txn)

	// The commit applied, its answer on the way: another node opens the file and reads.
	ofh := other.open(ino).Fh
	cached := other.read(ino, ofh, 4096, 4096)
	other.ok(other.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: ofh}))
	other.ok(other.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: ofh}))

	h.answerChunk(slow[0])
	h.serve()
	h.ok(w2)
	h.held = false
	h.m.TxnDone(&h.ctx, commit.Token, &r, nil, &h.out)
	h.serve()
	h.ok(c1)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh2}))

	// Process 2 closed: an open since must show its write, so keep no page that lacks it.
	if o := other.open(ino); o.Flags&fuseproto.OpenKeepCache != 0 && !bytes.Equal(cached, h.data[ino][4096:]) {
		t.Errorf("an open after process 2's close keeps the page read before its write: %x, stored %x", cached[:8], h.data[ino][4096:4104])
	}
}
