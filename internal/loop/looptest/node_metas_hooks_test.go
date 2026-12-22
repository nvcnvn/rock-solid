package looptest

import (
	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// nodeMetaHooks is what a test holds back from a nodeMetas' device and records of what it sends.
type nodeMetaHooks struct {
	// stall drops each piece the replica of owner stallOwner replies for a checkpoint, which then
	// never ends; stalled counts them.
	stall      bool
	stallOwner uint32
	stalled    int
	// holdRemoved keeps each removal a replica replies from the device, in heldRemoved.
	holdRemoved bool
	heldRemoved []loop.Reply
	// watched counts the device's requests for a chunk operation to the loop watch.
	watch   core.NodeID
	watched int
	// exports are the device's answers to the client's export steps, in order.
	exports []meta.ExportAnswer
}

// keeps reports whether r is held back from the device.
func (h *nodeMetaHooks) keeps(r loop.Reply) bool {
	switch {
	case h.stall && r.Kind == loop.ReplyPiece && r.Owner == h.stallOwner:
		h.stalled++
	case h.holdRemoved && r.Kind == loop.ReplyRemoved:
		h.heldRemoved = append(h.heldRemoved, r)
	default:
		return false
	}
	return true
}

// sent records a message the device sends.
func (h *nodeMetaHooks) sent(pool core.BufPool, a *core.Action) {
	if h.watch != (core.NodeID{}) && a.Peer == h.watch && !a.Msg.Group() && chunkstore.DecodeLeaseRequest(a.Msg.Inline(), 0, new(chunkstore.LeaseRequest)) != nil {
		h.watched++
	}
	var ea meta.ExportAnswer
	if a.Peer == nodeMetaPeer && meta.DecodeExportAnswer(pool, &a.Msg, &ea) == nil {
		ea.KVs = nil
		h.exports = append(h.exports, ea)
	}
}
