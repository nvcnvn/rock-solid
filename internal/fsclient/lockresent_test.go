package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"go.etcd.io/raft/v3"
)

// A thread waits in F_SETLKW for a lock another node excludes, and another thread of its process closes another open file of the file.
// The other node lets go, and the waiting call's change of the key lands, but its answer is lost with the shard's leader, so it goes
// again. The lock given after the close returned is kept.
func TestALockWhoseChangeGoesAgainAcrossACloseIsKept(t *testing.T) {
	for _, late := range []string{"node", "other node"} {
		a := newMount(t, Config{})
		b := otherNode(a)
		ino, fh := a.create(meta.RootInode, "f")
		fh2, bh := a.open(ino).Fh, b.open(ino).Fh
		a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 2, 0, 0, fuseproto.LockRead, false)))
		a.held = true
		w := a.send(lk(fuseproto.OpSetlkw, ino, fh, 2, 0, 0, fuseproto.LockWrite, false))
		rd := a.reads[0]
		a.reads = nil
		a.answerRead(rd)
		a.serve()
		b.ok(b.send(lk(fuseproto.OpSetlk, ino, bh, 9, 0, 0, fuseproto.LockRead, false)))
		a.ok(a.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh2, LockOwner: 2}))
		if answered(a, w) {
			t.Fatal("given an exclusive lock beside the other node's")
		}
		b.ok(b.send(lk(fuseproto.OpSetlk, ino, bh, 9, 0, 0, fuseproto.LockUnlock, false)))
		x := a.sent[0]
		a.sent = nil
		var r meta.Result
		if err := a.s.Apply(x.Txn, &r); err != nil || r.FailedCheck != -1 {
			t.Fatal(err, r.FailedCheck)
		}
		a.m.TxnDone(&a.ctx, x.Token, nil, raft.ErrProposalDropped, &a.out)
		a.serve()
		a.settle()
		a.ok(w)
		if late == "node" {
			if polled(a, a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, 0, fuseproto.LockWrite, false))) == 0 {
				t.Errorf("%s: another process locks exclusive what the waiting call was given exclusive", late)
			}
		} else if polled(b, b.send(lk(fuseproto.OpSetlk, ino, bh, 9, 0, 0, fuseproto.LockWrite, false))) == 0 {
			t.Errorf("%s: it locks exclusive what the waiting call was given exclusive", late)
		}
	}
}
