package fsclient

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A write acknowledged while a commit of its file is in flight is committed by its own process's
// close, whether it was sent before the last write that commit counts, as asynchronous O_DIRECT
// writes complete, or after it on a wall clock that stepped back: a node that read the bytes before
// they were stored drops them at its next open.
func TestAWriteAckedWhileACommitIsInFlightIsCommittedByItsOwnClose(t *testing.T) {
	for _, clockBack := range []bool{false, true} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, words(1, 0, 8192)))
		h.ok(h.sync(fuseproto.OpFlush, ino, fh))
		fh2 := h.open(ino).Fh
		other := otherNode(h)
		other.entry(other.lookup(meta.RootInode, "f"))

		h.held = true
		var w2 uint64
		if !clockBack {
			w2 = h.write(ino, fh2, 4096, words(3, 4096, 4096))
		}
		w1 := h.write(ino, fh, 0, words(2, 0, 4096))
		h.answerChunk(h.chunks[len(h.chunks)-1])
		h.chunks = h.chunks[:len(h.chunks)-1]
		h.serve()
		h.ok(w1)
		c1 := h.sync(fuseproto.OpFlush, ino, fh)
		commit := h.sent[0]
		r := h.apply(commit.Txn)

		// The commit applied and its answer is on the way: another node opens the file and reads.
		ofh := other.open(ino).Fh
		cached := other.read(ino, ofh, 4096, 4096)
		other.ok(other.sync(fuseproto.OpFlush, ino, ofh))
		other.ok(other.sync(fuseproto.OpRelease, ino, ofh))

		if clockBack {
			h.now -= 1000
			w2 = h.write(ino, fh2, 4096, words(3, 4096, 4096))
		}
		h.answerChunk(h.chunks[0])
		h.serve()
		h.ok(w2)
		h.held = false
		h.m.TxnDone(&h.ctx, commit.Token, &r, nil, &h.out)
		h.serve()
		h.ok(c1)
		h.ok(h.sync(fuseproto.OpFlush, ino, fh2))

		if o := other.open(ino); o.Flags&fuseproto.OpenKeepCache != 0 && !bytes.Equal(cached, h.data[ino][4096:]) {
			t.Errorf("clock back %v: an open after process 2's close keeps the page read before its write: %x, stored %x", clockBack, cached[:8], h.data[ino][4096:4104])
		}
	}
}
