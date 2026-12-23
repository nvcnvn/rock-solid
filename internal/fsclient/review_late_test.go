package fsclient

import (
	"errors"
	"testing"

	"go.etcd.io/raft/v3"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A copy of an rm's, rmdir's or mv's Txn is on its way to the leader, left by a daemon that died or by a lost
// connection, after which the live daemon sent it again. The one sent again finds the name moved away and the
// call answers ENOENT. The other node moves the file back, and then the copy arrives, at a leader that checks
// its sender. A dead daemon's is refused, and an rm's does nothing, as the moves moved the file's ctime, which
// it checks.
func TestReview476ALateCopyDoesNothingOnceItsCallFailed(t *testing.T) {
	root := uint64(meta.RootInode)
	for name, r := range map[string]fuseproto.Request{
		"unlink": {Opcode: fuseproto.OpUnlink, NodeID: root, Name: []byte("f")},
		"rmdir":  {Opcode: fuseproto.OpRmdir, NodeID: root, Name: []byte("f")},
		"rename": {Opcode: fuseproto.OpRename, NodeID: root, Name: []byte("f"), NewDir: root, NewName: []byte("g")},
	} {
		for _, from := range []string{"dead daemon", "lost connection"} {
			t.Run(name+", "+from, func(t *testing.T) {
				h := newMount(t, Config{})
				if name == "rmdir" {
					h.mkdir(root, "f")
				} else {
					h.create(root, "f")
				}
				f := h.names("f")
				o := h.another()
				h.held = true
				r.Unique = h.send(r)
				h.untilTxn()
				first := h.sent[0]
				late := cloneTxn(first.Txn)
				h.reads, h.sent = nil, nil
				u, inc := r.Unique, uint64(1)
				if from == "dead daemon" {
					h.restart()
					u, inc = h.resend(r), 2
				} else {
					h.m.TxnDone(&h.ctx, first.Token, nil, raft.ErrProposalDropped, &h.out)
					h.serve()
				}
				h.untilTxn()
				o.ok(o.rename(root, "f", root, "k"))
				s := h.sent[0]
				h.sent, h.held = nil, false
				h.answerTxn(s)
				h.serve()
				h.errno(u, ENOENT)
				o.ok(o.rename(root, "k", root, "f"))
				err := h.lateTo(&late, 7, 1, chunkstore.SessionTable{Version: 2, Acked: 2, Next: 9, Live: []uint64{7, 8}, Nodes: []uint32{1, 2}, Incs: []uint64{inc, 1}}, false)
				t.Logf("the leader answered the copy: %v", err)
				if from == "dead daemon" && !errors.Is(err, meta.ErrFenced) {
					t.Errorf("the leader took a dead daemon's Txn")
				}
				if got := h.names("f"); got != f {
					t.Errorf("f names %#x, not %#x: the call answered ENOENT and did its work later", got, f)
				}
			})
		}
	}
}
