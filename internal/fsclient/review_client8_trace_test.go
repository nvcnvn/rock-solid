package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// Two truncates of the code's that the recall model's trace check finds no step for, both older than this change: seeds
// 19, 419380744 and 419380757 of TestConformRecallTruncate end so.
//   - same-size: a node with uncommitted writes truncates the file to the size another node's truncate just left it.
//   - stale-claim: a node wrote below its size while the commit of that size was in flight, so it still counts the whole
//     size as its own; another node cuts the file, and it cuts it further, naming the size it counts.
func TestReviewTruncatesTheRecallTraceCheckHasNoStepFor(t *testing.T) {
	for _, crash := range []bool{false, true} {
		f := &fileTrace{}
		h := newMount(t, Config{Trace: f.on(1)})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, make([]byte, 20480)))
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
		o := h.beside(1)
		o.m.cfg.Trace = f.on(2)
		o.entry(o.lookup(meta.RootInode, "f"))
		ofh := o.open(ino).Fh
		cut := func(m *mount, size uint64) {
			m.ok(m.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: size}}))
		}
		name := "recall-review-same-size"
		if crash {
			name = "recall-review-stale-claim"
			o.ok(o.write(ino, ofh, 20480, make([]byte, 4096)))
			o.held = true
			c := o.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: ofh})
			o.settleToTxn()
			txn := o.takeSent()[0]
			w := o.write(ino, ofh, 0, make([]byte, 512))
			o.chunksLand()
			o.answerTxn(txn)
			o.held = false
			o.serve()
			o.settle()
			o.ok(c)
			o.ok(w)
			cut(h, 16384)
			cut(o, 8192)
		} else {
			o.ok(o.write(ino, ofh, 8192, make([]byte, 4096)))
			cut(h, 4096)
			cut(o, 4096)
		}
		f.write(t, name)
	}
}
