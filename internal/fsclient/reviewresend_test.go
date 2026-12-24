package fsclient

import (
	"testing"

	"go.etcd.io/raft/v3"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// ownCutAnsweredByRecord has a node's daemon die before its cut of "f" to 0 bytes landed. The successor
// acknowledges "abc" past the file's 3 bytes and serves the call sent again: its own cut lands with the answer
// lost, the record answers, and the call returns. No drain of the cut's purge has run yet.
func ownCutAnsweredByRecord(t *testing.T, open bool) (h *mount, ino, fh uint64) {
	var call fuseproto.Request
	if open {
		h, ino, call, _ = cutThenKilled(t)
	} else {
		h, ino = othersFile(t)
		call = fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize}}
		h.killedAt(&call, truncates(h, ino))
	}
	h.restart()
	h.held = false
	h.entry(h.lookup(meta.RootInode, "f"))
	fh = h.open(ino).Fh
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
	h.until(never)
	h.held = false
	h.ok(u)
	return h, ino, fh
}

func bothCuts(t *testing.T, f func(t *testing.T, open bool)) {
	t.Run("truncate", func(t *testing.T) { f(t, false) })
	t.Run("open with O_TRUNC", func(t *testing.T) { f(t, true) })
}

// Once the call returned, a stat on its node says the size it set, and a read past it gives nothing.
func TestReviewAResentCutOfTheSuccessorsOwnIsSeenOnceItReturns(t *testing.T) {
	bothCuts(t, func(t *testing.T, open bool) {
		h, ino, fh := ownCutAnsweredByRecord(t, open)
		if got := h.getattrSize(ino); got != 0 {
			t.Errorf("the call cut the file to 0 bytes and returned, and a stat says %d", got)
		}
		if got := h.read(ino, fh, 0, 64); len(got) != 0 {
			t.Errorf("the call cut the file to 0 bytes and returned, and a read gives %q", got)
		}
	})
}

// Once the call returned, a record appended under the file's lock is the file's first.
func TestReviewAnAppendAfterAResentCutOfTheSuccessorsOwnStartsTheFile(t *testing.T) {
	bothCuts(t, func(t *testing.T, open bool) {
		h, ino, fh := ownCutAnsweredByRecord(t, open)
		h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
		h.held = true
		w := h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Size: 3, Data: []byte("new"), Flags: openAppend})
		steps := func() {
			for range 50 { // A read that polls the purge entry comes again until the purge ends.
				h.step()
			}
		}
		steps()
		h.m.Drain(&h.ctx, h.ask(ino), &h.out)
		h.serve()
		steps()
		h.purgeNow(ino)
		steps()
		h.held = false
		h.ok(w)
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		o := otherNode(h)
		o.entry(o.lookup(meta.RootInode, "f"))
		if got := o.read(ino, o.open(ino).Fh, 0, 64); string(got) != "new" {
			t.Errorf("another node reads %q of a file cut to 0 bytes and appended \"new\"", got)
		}
	})
}

// A daemon that lives on truncates below its own acknowledged writes, and the truncate's answer is lost, so
// the record of its own Txn answers: the call returns with the claim of those writes ended, as with the
// first answer. The kernel sent the call once.
func TestReviewALiveDaemonsCutAnsweredByItsRecordEndsEarlierWrites(t *testing.T) {
	h, ino := othersFile(t)
	h.entry(h.lookup(meta.RootInode, "f"))
	fh := h.open(ino).Fh
	h.ok(h.write(ino, fh, 3, []byte("abc")))
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize}})
	cut := h.until(truncates(h, ino))
	if cut.Txn == nil {
		t.Fatal("the call sent no truncate")
	}
	h.apply(cut.Txn)
	h.m.TxnDone(&h.ctx, cut.Token, nil, raft.ErrProposalDropped, &h.out)
	h.until(never)
	h.held = false
	h.ok(u)
	if got := h.getattrSize(ino); got != 0 {
		t.Errorf("the call cut the file to 0 bytes and returned, and a stat says %d", got)
	}
}
