package fsclient

import (
	"fmt"
	"testing"

	"go.etcd.io/raft/v3"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// Another node makes the name before each of an open's creates and removes it before the daemon reads it: an
// open with O_CREAT and no O_EXCL never answers EEXIST. It makes the file once the other stops, or opens the
// other's, which it cuts if O_TRUNC says so, also when the first create went twice.
func TestAnOpenThatMayCreateNeverAnswersThatTheFileExists(t *testing.T) {
	const root, rounds = meta.RootInode, 5
	for _, flags := range []uint32{2, 2 | oTrunc} {
		for _, stays := range []bool{false, true} {
			for _, lost := range []bool{false, true} {
				t.Run(fmt.Sprintf("flags %#o, the last file stays %t, an answer lost %t", flags, stays, lost), func(t *testing.T) {
					h := newMount(t, Config{})
					h.create(root, "warm")
					o := h.another()
					h.held = true
					u := h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: root, Name: []byte("f"), Mode: uint32(meta.ModeFile | 0o644), Flags: flags})
					creates := func(tx *meta.Txn) bool { return tx.Ops[0].Kind == meta.OpCheck && tx.Ops[0].Absent }
					var last uint64
					for i := range rounds {
						s := h.until(creates)
						if s.Txn == nil {
							t.Fatalf("no create in round %d", i)
						}
						last, _ = o.create(root, "f")
						if a := h.attr(last); i == rounds-1 {
							a.Size = 5
							h.setAttr(last, a)
						}
						if lost && i == 0 {
							h.m.TxnDone(&h.ctx, s.Token, nil, raft.ErrProposalDropped, &h.out)
							s = h.until(creates)
						}
						h.answerTxn(s)
						if i < rounds-1 || !stays {
							o.ok(o.unlink("f"))
						}
					}
					h.until(never)
					if stays && lost && flags&oTrunc != 0 {
						h.errno(u, ESTALE) // No replay ID is left for the cut: the kernel sends the open again.
						return
					}
					e := h.entry(u)
					if (e.NodeID == last) != stays || e.NodeID != h.names("f") {
						t.Errorf("opened %#x, f names %#x, the other node's last file %#x", e.NodeID, h.names("f"), last)
					}
					if want := map[bool]uint64{true: 5}[stays && flags&oTrunc == 0]; h.attr(e.NodeID).Size != want {
						t.Errorf("the file holds %d bytes, want %d", h.attr(e.NodeID).Size, want)
					}
				})
			}
		}
	}
}

// An open that opened another node's file does not make the name later, once that file is gone, by a copy of its
// create that a lost connection left on its way.
func TestAnOpenThatFoundTheFileDoesNotMakeItLater(t *testing.T) {
	h := newMount(t, Config{})
	h.create(meta.RootInode, "warm")
	o := h.another()
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: uint32(meta.ModeFile | 0o644), Flags: 2})
	h.untilTxn()
	late := cloneTxn(h.sent[0].Txn)
	h.m.TxnDone(&h.ctx, h.sent[0].Token, nil, raft.ErrProposalDropped, &h.out)
	h.sent = nil
	f, _ := o.create(meta.RootInode, "f")
	h.until(never)
	if e := h.entry(u); e.NodeID != f {
		t.Fatalf("opened %#x, want the other node's %#x", e.NodeID, f)
	}
	o.ok(o.unlink("f"))
	h.apply(&late)
	if got := h.names("f"); got != 0 {
		t.Errorf("f names %#x, made after the open answered", got)
	}
}

// An interrupted open whose name comes and goes at every try ends with EINTR once a try's check failed.
func TestAnInterruptedOpenThatMayCreateEndsOnceItsTryFails(t *testing.T) {
	h := newMount(t, Config{})
	h.create(meta.RootInode, "warm")
	o := h.another()
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: uint32(meta.ModeFile | 0o644), Flags: 2})
	h.untilTxn()
	h.send(fuseproto.Request{Opcode: fuseproto.OpInterrupt, Interrupted: u})
	o.create(meta.RootInode, "f")
	h.answerTxn(h.sent[0])
	h.sent = nil
	o.ok(o.unlink("f"))
	h.until(never)
	h.errno(u, EINTR)
	if got := h.names("f"); got != 0 {
		t.Errorf("f names %#x after an open that answered EINTR", got)
	}
}

// An open whose create went twice under each of its replay IDs, the name gone again each time, has none left to
// make the file under: it answers ESTALE, not EEXIST, and the kernel sends it again.
func TestAnOpenWithNoReplayIDLeftForItsCreateAnswersESTALE(t *testing.T) {
	h := newMount(t, Config{})
	h.create(meta.RootInode, "warm")
	o := h.another()
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: uint32(meta.ModeFile | 0o644), Flags: 2})
	for range 2 {
		h.untilTxn()
		h.m.TxnDone(&h.ctx, h.sent[0].Token, nil, raft.ErrProposalDropped, &h.out)
		h.sent = nil
		h.serve()
		o.create(meta.RootInode, "f")
		h.answerTxn(h.sent[0])
		h.sent = nil
		o.ok(o.unlink("f"))
		h.serve()
	}
	h.until(never)
	h.errno(u, ESTALE)
}
