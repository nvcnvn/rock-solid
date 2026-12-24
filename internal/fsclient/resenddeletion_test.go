package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// The dead daemon's cut landed and its purge ran. Beside the open the kernel sends again, a process of the node
// writes "abc" and hears it is done. Another node removes the file, the owner counts the node's session as
// fenced, which the node has not heard, and frees the file between the two reads that follow the record's answer:
// the attributes read are the file's, the purge entry its deletion's. No truncate came after "abc", so the node
// still reads it, as it does without the rule (replayShowsCut).
func TestADeletionsPurgeEndsNoWriteMadeAfterAResentCut(t *testing.T) {
	for _, plant := range []bool{true, false} {
		h, ino, open, cut := cutThenKilled(t)
		h.apply(cut.Txn)
		h.purgeNow(ino)
		h.restart()
		h.m.plant.replayShowsCut = plant
		h.resend(open)
		reads := h.reads
		h.reads, h.held = nil, false
		h.entry(h.lookup(meta.RootInode, "f"))
		fh := h.open(ino).Fh
		h.ok(h.write(ino, fh, 0, []byte("abc")))
		h.reads, h.held = reads, true
		again := h.until(truncates(h, ino))
		if again.Txn == nil {
			t.Fatal("the resent open asks for no record")
		}
		h.answerTxn(again)
		h.serve()
		if len(h.reads) != 2 {
			t.Fatalf("%d reads after the record's answer, want the attributes and the purge entry", len(h.reads))
		}
		a := h.attr(ino)
		a.Nlink, a.Ctime = 0, meta.Ctime(&a, 0)
		h.setAttr(ino, a) // The removal of its last link, all but the name.
		h.step()
		f := meta.FS{Volume: vol}
		if err := f.Free(ino, &a, nil); err != nil {
			t.Fatal(err)
		}
		if r := h.apply(&f.Txn); r.FailedCheck != -1 {
			t.Fatal(r)
		}
		h.step()
		h.reads, h.sent, h.held = nil, nil, false
		errno, got := h.reply(h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Size: 64}))
		if errno != 0 || string(got) != "abc" {
			t.Errorf("planted %v: the node reads %q, errno %d, of the \"abc\" it wrote after the cut", plant, got, errno)
		}
	}
}

// As above, but what follows the write is a settle of the file by its owner, whose entry spares what the node
// wrote: "abc" stays, for the node and once synced for another.
func TestASettlesPurgeEndsNoWriteMadeAfterAResentCut(t *testing.T) {
	h, ino, open, cut := cutThenKilled(t)
	h.apply(cut.Txn)
	h.purgeNow(ino)
	h.restart()
	u := h.resend(open)
	reads := h.reads
	h.reads, h.held = nil, false
	h.entry(h.lookup(meta.RootInode, "f"))
	fh := h.open(ino).Fh
	h.ok(h.write(ino, fh, 0, []byte("abc")))
	h.reads, h.held = reads, true
	again := h.until(truncates(h, ino))
	a := h.attr(ino)
	f := meta.FS{Volume: vol}
	if err := f.Settle(ino, &a, a.Ctime+1); err != nil {
		t.Fatal(err)
	}
	if r := h.apply(&f.Txn); r.FailedCheck != -1 {
		t.Fatal(r)
	}
	h.answerTxn(again)
	h.until(never)
	h.held = false
	if e := h.entry(u); e.Attr.Size != 3 {
		t.Errorf("the open answers size %d, want 3", e.Attr.Size)
	}
	if got := h.read(ino, fh, 0, 64); string(got) != "abc" {
		t.Errorf("the node reads %q of the \"abc\" it wrote", got)
	}
}

// The purge entry's read is one more that the call waits for, sent beside that of the attributes: the call ends
// with the later of the two, whichever it is, and fails with either.
func TestAResentCutWaitsForBothReadsAfterItsRecord(t *testing.T) {
	for i := range 4 {
		first, fails := i&1, i&2 != 0
		h, ino := othersFile(t)
		call := fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize}}
		h.apply(h.killedAt(&call, truncates(h, ino)).Txn)
		h.restart()
		u := h.resend(call)
		h.answerTxn(h.until(truncates(h, ino)))
		h.serve()
		if len(h.reads) != 2 {
			t.Fatalf("%d reads after the record's answer, want 2 at once", len(h.reads))
		}
		h.answerRead(h.reads[first])
		h.serve()
		if h.replied(u) {
			t.Error("the call returned with one read unanswered")
		}
		if fails {
			h.m.ReadFailed(&h.ctx, h.reads[1-first].Token, &h.out)
		} else {
			h.answerRead(h.reads[1-first])
		}
		h.serve()
		if errno, _ := h.reply(u); (errno != 0) != fails {
			t.Errorf("read %d failed %v, and the call answers %d", 1-first, fails, errno)
		}
	}
}
