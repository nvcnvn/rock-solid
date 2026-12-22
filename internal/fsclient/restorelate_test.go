package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A mkdir sent before a restore, its answer lost, whose connection's loss the client notices only
// once it has a new session and the restored group's map, fails: sent again to the restored group
// it would make its slot's counter anew, and the slot's lost files' inode numbers with it. One whose
// session goes on is sent again.
func TestAMkdirSentBeforeARestoreIsNotSentToTheRestoredGroup(t *testing.T) {
	for _, session := range []uint64{7, 8} {
		h := newMount(t, Config{})
		h.mkdir(meta.RootInode, "first")
		g, out := h.gate(7)
		at := core.NodeID{Node: 77, Loop: 1}
		mapped := func(group uint64) {
			g.SetMembership(&h.ctx, []meta.Group{{ID: 1}, {ID: group, Start: []byte{meta.SpaceVolume}, Voters: []meta.Replica{{ID: 1, Node: at.Node, Disk: 9}}}}, []meta.DiskAddr{{Disk: 9, At: at}}, out)
		}
		sent := func(group uint64) (n int) {
			for i := range out.Actions {
				a := &out.Actions[i]
				if to, kind, _, ok := meta.Peek(&a.Msg); a.Kind == core.ActNetSend && ok && kind == meta.KindTxn && to == group {
					n++
				}
			}
			return n
		}
		mapped(2)
		h.held = true
		u := h.send(fuseproto.Request{Opcode: fuseproto.OpMkdir, NodeID: meta.RootInode, Name: []byte("d"), Mode: 0o755})
		if len(h.sent) != 1 {
			t.Fatalf("a mkdir sent %d Txns", len(h.sent))
		}
		g.txn(&h.ctx, h.sent[0])
		if sent(2) != 1 {
			t.Fatal("the mkdir's Txn did not go to its group's leader")
		}
		g.SetSession(&h.ctx, session, meta.SessionLease, out)
		mapped(3)
		out.Reset()
		g.OnEvent(&h.ctx, &core.Event{Kind: core.EvPeerLost, Peer: at}, out)
		if session == 7 {
			if sent(3) != 1 {
				t.Fatal("a mkdir whose session goes on was not sent again")
			}
			continue
		}
		h.out.Replies = out.Replies
		h.serve()
		if h.errno(u, EIO); sent(3) != 0 {
			t.Fatal("a mkdir from before the restore was sent to the restored group")
		}
	}
}
