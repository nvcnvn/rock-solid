package fsclient

import (
	"fmt"
	"testing"

	"go.etcd.io/raft/v3"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// cutThenKilled has the mount open another node's file of 3 bytes with O_CREAT and O_TRUNC and returns the
// open and its cut, neither applied nor answered.
func cutThenKilled(t *testing.T) (h *mount, ino uint64, open fuseproto.Request, cut TxnSend) {
	h = newMount(t, Config{})
	h.mkdir(meta.RootInode, "warm")
	ino, _ = h.beside(5).create(meta.RootInode, "f")
	a := h.attr(ino)
	a.Size = 3
	h.setAttr(ino, a)
	h.held = true
	open = truncOpen
	open.Unique = h.send(open)
	if cut = h.until(truncates(h, ino)); cut.Txn == nil {
		t.Fatal("the open sent no truncate")
	}
	h.reads, h.sent, h.openers = nil, nil, nil
	return h, ino, open, cut
}

// The dead daemon cut the file. Beside the open the kernel sends its successor again, another process of
// the node writes and syncs "abc", then writes "def": both stay, as the cut came before them.
func TestAReplayedCutKeepsWhatAnotherProcessWroteSince(t *testing.T) {
	for _, lost := range []bool{false, true} {
		for _, inFlight := range []bool{false, true} {
			t.Run(fmt.Sprintf("the session is lost %t, def is written while the open asks for its record %t", lost, inFlight), func(t *testing.T) {
				h, ino, open, cut := cutThenKilled(t)
				h.apply(cut.Txn)
				h.purgeNow(ino)
				if lost {
					h.restartLost(open.Unique)
				} else {
					h.restart()
				}
				u := h.resend(open)
				reads := h.reads
				h.reads, h.held = nil, false
				h.entry(h.lookup(meta.RootInode, "f"))
				fh := h.open(ino).Fh
				h.ok(h.write(ino, fh, 0, []byte("abc")))
				h.ok(h.sync(fuseproto.OpFsync, ino, fh))
				def := func() {
					h.held = false
					h.ok(h.write(ino, fh, 3, []byte("def")))
					h.held = true
				}
				if !inFlight {
					def()
				}
				h.reads, h.held = reads, true
				again := h.until(truncates(h, ino))
				if again.Txn == nil {
					t.Fatal("the resent open asks for no record")
				}
				if inFlight {
					def()
				}
				h.answerTxn(again)
				h.until(never)
				h.held = false
				if e := h.entry(u); e.NodeID != ino || e.Attr.Size != 6 {
					t.Fatalf("the open answered inode %#x of size %d, want %#x of size 6", e.NodeID, e.Attr.Size, ino)
				}
				h.ok(h.sync(fuseproto.OpFsync, ino, fh))
				o := otherNode(h)
				o.entry(o.lookup(meta.RootInode, "f"))
				if got := o.read(ino, o.open(ino).Fh, 0, 64); string(got) != "abcdef" {
					t.Fatalf("another node reads %q", got)
				}
			})
		}
	}
}

// The dead daemon's cut never landed, and its successor's own does, after another process of the node wrote
// "abc", but its answer is lost: the record it is then answered by is of that cut, whose purge takes "abc".
func TestACutOfTheSuccessorsOwnAnsweredByItsRecordEndsEarlierWrites(t *testing.T) {
	h, ino, open, _ := cutThenKilled(t)
	h.restart()
	h.held = false
	h.entry(h.lookup(meta.RootInode, "f"))
	fh := h.open(ino).Fh
	h.ok(h.write(ino, fh, 3, []byte("abc")))
	h.held = true
	u := h.resend(open)
	cut := h.until(truncates(h, ino))
	if cut.Txn == nil {
		t.Fatal("the resent open sent no truncate")
	}
	if r := h.apply(cut.Txn); r.FailedCheck != -1 {
		t.Fatal(r)
	}
	h.m.TxnDone(&h.ctx, cut.Token, nil, raft.ErrProposalDropped, &h.out)
	h.until(never)
	h.held = false
	h.entry(u)
	h.m.Drain(&h.ctx, h.ask(ino), &h.out)
	h.serve()
	h.purgeNow(ino)
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	if got := h.attr(ino).Size; got != 0 {
		t.Fatalf("the file holds %d bytes, its cut purged them", got)
	}
}
