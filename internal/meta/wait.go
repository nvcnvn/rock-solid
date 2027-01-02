package meta

import "github.com/nvcnvn/rock-solid/internal/core"

// wait is a Txn proposed: its group, the loop and token it came under, the inode it makes an
// orphan, if any, and the first it puts a purge entry of, if any.
type wait struct {
	group    uint64
	peer     core.NodeID
	token    uint64
	orphan   inodeAt
	orphaned bool
	purge    inodeAt
	purges   bool
	// from is who sent it, and shard the replica, where it asks for an open.
	from  Sender
	shard *Shard
}

// wait is the wait of sv.t, sent to s of group under token from peer.
func (sv *Server) wait(group uint64, s *Shard, peer core.NodeID, token uint64) wait {
	at, ok := puts(group, &sv.t, SlotOrphan)
	purge, purges := puts(group, &sv.t, SlotPurge)
	w := wait{group: group, peer: peer, token: token, orphan: at, orphaned: ok, purge: purge, purges: purges}
	if sv.t.From.Opens.Inode != 0 {
		w.from, w.shard = sv.t.From, s
	}
	return w
}
