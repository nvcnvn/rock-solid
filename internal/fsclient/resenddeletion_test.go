package fsclient

import (
	"fmt"
	"testing"

	"go.etcd.io/raft/v3"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// freeNow has ino's owner free it, as it does once it counts every session that had it open as fenced.
func (h *mount) freeNow(ino uint64) {
	h.t.Helper()
	f, a := meta.FS{Volume: vol}, h.attr(ino)
	if err := f.Free(ino, &a, nil); err != nil {
		h.t.Fatal(err)
	}
	if r := h.apply(&f.Txn); r.FailedCheck != -1 {
		h.t.Fatal(r)
	}
}

// The dead daemon's cut landed and its purge ran. Beside the open the kernel sends again, a process of the
// node writes "abc" and hears it is done. Another node removes the file, the owner counts the node's session as
// fenced, which the node has not heard, and frees the file between the two reads that follow the record's answer:
// the attributes read are the file's, the purge entry its deletion's. No truncate came after "abc", so the open
// takes the file for gone, not for cut: it ends no claim, and fails. A read there gives "abc" or fails.
func TestADeletionsPurgeHidesNoWriteMadeAfterAResentCut(t *testing.T) {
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
	h.freeNow(ino)
	h.until(never)
	h.held = false
	h.errno(u, ESTALE)
	if got := shown(h.m.node(ino)).Size; got != 3 {
		t.Errorf("the node claims %d bytes of the 3 it wrote after the cut", got)
	}
	errno, got := h.reply(h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Size: 64}))
	if errno != int32(EIO) && (errno != 0 || string(got) != "abc") {
		t.Errorf("the node reads %q, errno %d, of the \"abc\" it wrote after the cut", got, errno)
	}
}

// A write waits for the purge of the dead daemon's cut, and the call sent again reads its entry, still there.
// The purge ends, the first write's poll finds the entry gone, and another write past the size is acknowledged
// before the call reads the attributes: sent under the cut's ctime, it stays, though the call read an entry,
// and also if another node's chmod moved the ctime on before that read. Planted (replayReadsOnce), the chmod has
// the call end its claim: an fsync that returned 0 leaves it out of the file. An open with O_TRUNC asks for its
// record only while the file is not empty, so another node wrote it since and cut it to 1 byte.
func TestAWriteMadeBetweenTheReadsAfterAResentCutStays(t *testing.T) {
	for i := range 8 {
		open, chmod, plant := i&1 != 0, i&2 != 0, i&4 != 0
		t.Run(fmt.Sprintf("open with O_TRUNC %t, a chmod before the read %t, planted %t", open, chmod, plant), func(t *testing.T) {
			writeBetweenReads(t, open, chmod, plant)
		})
	}
}

func writeBetweenReads(t *testing.T, open, chmod, plant bool) {
	h, ino := othersFile(t)
	size := uint64(2)
	call := fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize | fuseproto.AttrMtimeNow, Size: size}}
	if open {
		call, size = truncOpen, 1
	}
	h.apply(h.killedAt(&call, truncates(h, ino)).Txn)
	if open {
		h.purgeNow(ino)
		a := h.beside(5)
		a.entry(a.lookup(meta.RootInode, "f"))
		afh := a.open(ino).Fh
		a.ok(a.write(ino, afh, 0, []byte("xyz")))
		a.ok(a.sync(fuseproto.OpFsync, ino, afh))
		a.resize(ino, size)
	}
	h.restart()
	h.m.plant.replayReadsOnce = plant
	h.held = false
	h.entry(h.lookup(meta.RootInode, "f"))
	fh := h.open(ino).Fh
	h.m.Drain(&h.ctx, h.ask(ino), &h.out)
	h.serve()
	h.held = true
	waits := h.write(ino, fh, size, []byte("a"))
	polls := h.reads
	h.reads = nil
	if len(polls) != 1 || h.replied(waits) {
		t.Fatalf("a write past the cut sent %d reads and is answered %t, want one of the purge entry and no answer", len(polls), h.replied(waits))
	}
	u := h.resend(call)
	again := h.until(truncates(h, ino))
	if again.Txn == nil {
		t.Fatal("the resent call asks for no record")
	}
	h.answerTxn(again)
	h.serve()
	if len(h.reads) != 2 {
		t.Fatalf("%d reads after the record's answer, want the attributes and the purge entry", len(h.reads))
	}
	entry := h.reads[1]
	h.reads = h.reads[:1]
	h.answerRead(entry)
	h.serve()
	h.purgeNow(ino)
	h.answerRead(polls[0])
	h.serve()
	w := h.write(ino, fh, size, []byte("abc"))
	for len(h.chunks) > 0 {
		c := h.chunks[0]
		h.chunks = h.chunks[1:]
		h.answerChunk(c)
		h.serve()
	}
	h.ok(w)
	if chmod {
		a := h.attr(ino)
		a.Mode ^= 0o100
		a.Ctime = meta.Ctime(&a, 0)
		h.setAttr(ino, a)
	}
	for h.step() {
	}
	h.held = false
	h.ok(u)
	h.ok(waits)
	lost := chmod && plant
	if got := h.read(ino, fh, size, 64); (string(got) != "abc") != lost {
		t.Errorf("the node reads %q of the \"abc\" it wrote", got)
	}
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	if got := h.attr(ino).Size; (got != size+3) != lost {
		t.Errorf("the file holds %d bytes of the %d synced", got, size+3)
	}
}

// Beside the open sent again a process writes "abc", and the file's owner settles the file. A settle's entry
// spares what the node wrote, so "abc" stays.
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

// The daemon's own cut landed with its answer lost, after "abc" was acknowledged past it. Between any two answers
// of the call sent again the daemon dies, or another node takes the file's last name and its owner frees it, whose
// entry holds the cut's too. After a death the next daemon answers the call and the file has the size it set; with
// the file gone the call says so.
func TestAResentCutEndsWellWhateverComesBetweenItsReads(t *testing.T) {
	for i := range 4 {
		open, frees := i&1 != 0, i&2 != 0
		t.Run(fmt.Sprintf("open with O_TRUNC %t, the file is freed %t", open, frees), func(t *testing.T) {
			for at := 0; resentCutMeets(t, open, frees, at); at++ {
			}
		})
	}
}

// resentCutMeets runs the call sent again with the event at step at, and reports whether it had that many steps.
func resentCutMeets(t *testing.T, open, frees bool, at int) (met bool) {
	h, ino := othersFile(t)
	call := fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize}}
	if open {
		call = truncOpen
	}
	h.killedAt(&call, truncates(h, ino))
	h.restart()
	h.held = false
	h.entry(h.lookup(meta.RootInode, "f"))
	fh := h.open(ino).Fh
	h.ok(h.write(ino, fh, 3, []byte("abc")))
	h.held = true
	u := h.resend(call)
	cut := h.until(truncates(h, ino))
	if cut.Txn == nil {
		t.Fatal("the call sent no truncate")
	}
	if r := h.apply(cut.Txn); r.FailedCheck != -1 {
		t.Fatal(r)
	}
	h.m.TxnDone(&h.ctx, cut.Token, nil, raft.ErrProposalDropped, &h.out)
	h.serve()
	for i := 0; !h.replied(u); i++ {
		if i == at {
			met = true
			if frees {
				a := h.attr(ino)
				a.Nlink, a.Ctime = 0, meta.Ctime(&a, 0)
				h.setAttr(ino, a)
				p, pending := h.purgeOf(ino)
				if !pending {
					t.Fatal("the cut left no entry")
				}
				f := meta.FS{Volume: vol}
				if err := f.Free(ino, &a, &p); err != nil {
					t.Fatal(err)
				}
				if r := h.apply(&f.Txn); r.FailedCheck != -1 {
					t.Fatal(r)
				}
			} else {
				h.restart()
				h.reads, h.sent, h.openers = nil, nil, nil
				u = h.resend(call)
			}
		}
		if len(h.openers) > 0 {
			tok := h.openers[0].Token
			h.openers = h.openers[1:]
			h.m.OpenerDone(&h.ctx, tok, &Creds{Override: true}, &h.out)
			h.serve()
		} else if !h.step() {
			t.Fatalf("event at step %d: the call is never answered", at)
		}
	}
	h.held = false
	errno, _ := h.reply(u)
	switch {
	case !met, !frees:
		if errno != 0 {
			t.Errorf("event at step %d: errno %d", at, errno)
		}
		if got := h.getattrSize(ino); got != 0 {
			t.Errorf("event at step %d: a stat says %d bytes, the call cut the file to none", at, got)
		}
	case errno != 0 && errno != int32(ESTALE) && errno != int32(ENOENT):
		t.Errorf("freed at step %d: errno %d", at, errno)
	}
	return met
}
