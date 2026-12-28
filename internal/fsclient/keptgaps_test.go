package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A commit that finds its file freed loses what the entry holds, and the state says so before the entry goes: state in, a kept
// write and two handles; events, the file freed and an fsync; state out, one state with the loss, for the handle the fsync did not tell too.
func TestTheStateTellsOfAFailedCommitsLossBeforeItsEntryGoes(t *testing.T) {
	h, a := keptMount(t, 64, 16)
	ino, fh := h.create(meta.RootInode, "f")
	other := h.openAs(ino, rdwr).Fh
	h.ok(h.write(ino, fh, 0, pattern(16)))
	h.free(ino)
	a.want("an fsync of a freed file", "flush [0,16), entry end 16, free, txn, state, clear, answer 5", func() { h.sync(fuseproto.OpFsync, ino, fh) })
	if len(a.told) != 1 {
		t.Fatalf("states %+v", a.told)
	}
	for _, hd := range a.told[0] {
		if hd.Fh == other && !hd.Untold {
			t.Errorf("the state written before the entry goes does not say that handle %d is to hear of the loss: %+v", other, hd)
		}
	}
}

// A node's own truncate ends its claim on the size past it though a write that ends at the new size lands beside it: state in, a file of
// 4096 synced bytes and a kept write past them, flushed; events, a cut to 4000 with a write of [3900, 4000) landing before its answer, another
// node's cut to 1000 and a crash; state out, no entry, and a successor that shows 1000 bytes.
func TestASuccessorShowsALowerCutAfterATruncateBesideAWrite(t *testing.T) {
	h, other, ino, fh := keptPast(t)
	h.held = true
	h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 4000}})
	h.landChunks()
	h.settleToTxn()
	txn := h.takeSent()
	if len(txn) != 1 {
		t.Fatalf("%d Txns in hand of the truncate", len(txn))
	}
	w := h.write(ino, fh, 3900, pattern(100))
	h.landChunks()
	if !h.replied(w) {
		t.Fatal("the write waits for the truncate")
	}
	h.answerTxn(txn[0])
	h.serve()
	h.held = false
	h.serve()
	if e := h.m.nodes[ino].entry; e.End != 0 {
		t.Errorf("the truncate stored the size; the entry claims %+v", e)
	}
	h.purgeNow(ino)
	other.resize(ino, 1000)
	h.keptSuccessor(true)
	h.open(ino)
	if s := h.sizeAnswered(ino); s != 1000 {
		t.Errorf("the successor shows %d bytes, not the 1000 the file was cut to", s)
	}
}
