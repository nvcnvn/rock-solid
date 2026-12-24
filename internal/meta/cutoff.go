package meta

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
)

// heardWithin is how lately a voter or a storage node, each of which speaks every second, must have spoken to count as heard.
const heardWithin = 2 * chunkstore.RetryAfter

// heardPeer is another voter's loop and when it last sent this one a lease frame, as every voter does each second.
type heardPeer struct {
	at    core.NodeID
	heard core.Tick
}

func (h *CtlHost) beatFrom(ctx *core.Context, from core.NodeID) {
	i := slices.IndexFunc(h.beats, func(p heardPeer) bool { return p.at == from })
	if i < 0 {
		i = len(h.beats)
		h.beats = append(h.beats, heardPeer{at: from})
	}
	h.beats[i].heard = ctx.Now
}

func lately(now, heard core.Tick) bool { return now-min(heard, now) < heardWithin }

// hearing sets cut to now while the voter is cut off itself, so that it cannot tell which node fell silent, whether it leads or
// will: no majority of the voters is in touch with it, it hears fewer than half of the nodes with disks that spoke to it
// within node_down_after, or it stood still, which may have cost it its connections; a Resumed says so where the clocks stood still with it. The one of two storage nodes that dies is
// half of them, and a lone voter is its own majority. The step timer has it called every StepInterval.
func (h *CtlHost) hearing(ctx *core.Context) {
	near, all := 0, 0
	for _, n := range h.nodes {
		if len(n.loops) > 0 && ctx.Now-n.heard < chunkstore.NodeDownAfter {
			all++
			if lately(ctx.Now, n.heard) {
				near++
			}
		}
	}
	since := ctx.Now - min(h.judged, ctx.Now)
	stood := h.judged != 0 && !lately(ctx.Now, h.judged)
	h.judged = ctx.Now
	if stood || !h.inTouch(ctx) || 2*near < all {
		h.cutOff(ctx)
	} else {
		h.calm += since
		if h.ctl != nil && h.ctl.det != nil {
			h.ctl.det.Calm(h.calm)
		}
	}
}

// cutOff notes that the voter is cut off itself now, and has its Control, if it leads, doubt who fell silent.
func (h *CtlHost) cutOff(ctx *core.Context) {
	h.cut = lease.Now(ctx)
	if h.ctl != nil {
		h.ctl.cut = h.cut
		if h.ctl.det != nil {
			h.ctl.doubt()
		}
	}
}

// inTouch reports whether this voter lately heard from enough others to make a majority of each half of its applied configuration.
func (h *CtlHost) inTouch(ctx *core.Context) bool {
	_, cs := h.shard.Raft().Applied()
	for _, half := range [...][]uint64{cs.Voters, cs.VotersOutgoing} {
		n := 0
		for _, id := range half {
			at, _ := h.shard.Raft().Node(id)
			if id == h.id || slices.ContainsFunc(h.beats, func(p heardPeer) bool { return p.at == at && lately(ctx.Now, p.heard) }) {
				n++
			}
		}
		if len(half) > 0 && 2*n <= len(half) {
			return false
		}
	}
	return true
}

// quietNodes are the nodes that spoke to this voter within MoveAfter, a failover's budget, on both its clocks. Every live
// node reports to every voter, so one that died with the old leader needs no grace: it counts as silent from its last
// report, or from the end of this loop's latest stop, with a heartbeat left at least. One silent here for longer may have
// spoken to the old leader until it died, over a link this voter lacks, and keeps the grace, as does one not heard since the
// voter was last cut off itself.
func (h *CtlHost) quietNodes(ctx *core.Context) []quietNode {
	h.hearing(ctx)
	var quiet []quietNode
	age := min(ctx.Now-ctx.Stood, chunkstore.NodeDownAfter-chunkstore.RetryAfter)
	for _, n := range h.nodes {
		if n.heard > h.cut.Boot && ctx.Now < n.heard+MoveAfter && ctx.Raw < n.raw+MoveAfter {
			quiet = append(quiet, quietNode{n.at.Node, lease.Time{Boot: max(n.heard, ctx.Now-min(age, ctx.Now)), Raw: max(n.raw, ctx.Raw-min(age, ctx.Raw))}})
		}
	}
	return quiet
}

// doubtFor is how long after it was cut off itself a leader marks no disk down for its silence: a live node may wait MoveAfter
// at a connection that died in the cut before it opens another, and its next heartbeat comes within a second.
const doubtFor = MoveAfter + chunkstore.RetryAfter

// doubt has the detector mark no disk down for its silence until both clocks show doubtFor since the cut.
func (c *Control) doubt() {
	if c.cut.Boot != 0 {
		c.det.Doubt(chunkstore.Grace{Boot: c.cut.Boot + doubtFor, Raw: c.cut.Raw + doubtFor})
	}
}

// CutOff is how long ago this leader was last cut off itself, and for how long yet it marks no disk down for its silence, false
// once it does again.
func (c *Control) CutOff(t lease.Time) (ago, left core.Tick, ok bool) {
	ago = t.Boot - min(c.cut.Boot, t.Boot)
	least := min(ago, t.Raw-min(c.cut.Raw, t.Raw))
	if c.cut.Boot == 0 || least >= doubtFor {
		return 0, 0, false
	}
	return ago, doubtFor - least, true
}
