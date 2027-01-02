package meta

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
)

// report takes a node's report from the loop it names, which pushes then go to, and answers it
// with the replicas the node is to delete, if any, and the disk membership. A report that names a
// replica of this group is a voter's, taken by voterReport.
func (h *CtlHost) report(ctx *core.Context, ev *core.Event, out *CtlHostOutput) {
	if DecodeNodeReport(ctx.Pool, &ev.Msg, &h.nr) != nil || h.nr.Node != ev.Peer.Node {
		return
	}
	if slices.ContainsFunc(h.nr.Replicas, func(r ReplicaReport) bool { return r.Group == h.group }) {
		h.reads(h.nr.Node, !h.nr.Unread)
		if h.ctl != nil {
			h.voterReport(ctx, &h.nr, ev.Peer, false, out)
		}
		return
	}
	i, ok := slices.BinarySearchFunc(h.nodes, ev.Peer.Node, func(n heardNode, id uint32) int { return cmp.Compare(n.at.Node, id) })
	if !ok {
		h.nodes = slices.Insert(h.nodes, i, heardNode{})
	}
	n := &h.nodes[i]
	back := !ok || ctx.Now-min(n.heard, ctx.Now) >= chunkstore.NodeDownAfter
	n.at, n.heard, n.raw, n.loops, n.formatting, n.addr = ev.Peer, ctx.Now, ctx.Raw, n.loops[:0], h.nr.Formatting, h.nr.Addr
	n.pending = append(n.pending[:0], h.nr.Pending...)
	for _, o := range h.nr.Opened {
		n.loops = append(n.loops, diskLoop{log: o.Log, loop: o.Loop})
	}
	h.hearing(ctx)
	if back {
		h.wait.back(ctx.Now)
	}
	if h.ctl == nil {
		h.redirect(ctx, ev.Peer, out)
		return
	}
	h.cout.Reset()
	if err := h.ctl.Heartbeat(ctx.Now, &h.nr, &h.cout); err != nil {
		out.Errs = append(out.Errs, err)
	}
	h.handOut(ctx, out)
	if h.dels = h.ctl.Deletes(h.nr.Node, h.leased(ctx), h.dels[:0]); len(h.dels) > 0 {
		a := core.Action{Kind: core.ActNetSend, Peer: ev.Peer, Reply: true}
		if EncodeDelete(ctx.Pool, h.group, h.dels, &a.Msg) == nil {
			out.Actions = append(out.Actions, a)
		}
	}
	if h.leased(ctx) {
		h.sendDisks(ctx, ev.Peer, out)
	}
}

// reportOwn reports the host's replica every reportInterval: to its Control while it has one, or
// else to every other member of its applied configuration, since the leader it knows may be stale:
// a halted replica takes no Raft message, and the next leader of a configuration that dropped the
// replica sends it none.
func (h *CtlHost) reportOwn(ctx *core.Context, out *CtlHostOutput) {
	r := h.shard.Raft()
	at, ok := r.Node(h.id)
	if !ok || h.err != nil || ctx.Now < h.reportAt {
		return
	}
	h.reportAt = ctx.Now + reportInterval
	if h.refuses(h.committedFormat(), out) {
		return
	}
	sets, err := h.appliedVoters()
	if err != nil && !h.unread {
		h.cannotRead(ctx, err, out)
		return
	}
	if err := h.held(&sets); err != nil {
		h.fail(err, out)
		return
	}
	if at := h.shard.State().Applied(); h.unread && at != h.unreadAt {
		h.unreadAt = at
		if _, err := h.read(h.shard.State(), r.Term()); err == nil {
			h.unread, h.term = false, 0
		}
	}
	var voters []uint64
	if len(h.own.Replicas) > 0 {
		voters = h.own.Replicas[0].Voters
	}
	h.own.Node, h.own.Release, h.own.Unread, h.own.Replicas = at.Node, h.release, h.unread, append(h.own.Replicas[:0], h.shard.Report(voters))
	h.own.Fenced = h.recs.fencedRecords(h.own.Fenced[:0])
	h.own.Deleted = h.recs.deletedRecords(h.own.Deleted[:0])
	if h.ctl != nil {
		h.voterReport(ctx, &h.own, at, true, out)
		return
	}
	_, cs := h.shard.Applied()
	h.members = append(append(append(append(h.members[:0], cs.Voters...), cs.VotersOutgoing...), cs.Learners...), cs.LearnersNext...)
	slices.Sort(h.members)
	for _, id := range slices.Compact(h.members) {
		to, known := r.Node(id)
		if id == h.id || !known {
			continue
		}
		a := core.Action{Kind: core.ActNetSend, Peer: to, Reply: true}
		if EncodeNodeReport(ctx.Pool, h.group, &h.own, &a.Msg) == nil {
			out.Actions = append(out.Actions, a)
		}
	}
}

// voterReport hands the Control a voter's report, its own when self, and answers it with the
// replicas the voter is to delete. A voter is sent no table, session table or disk membership.
func (h *CtlHost) voterReport(ctx *core.Context, nr *NodeReport, from core.NodeID, self bool, out *CtlHostOutput) {
	h.ctl.VoterReport(ctx.Now, nr.Node, nr.Release, nr.Replicas)
	if removed, _ := h.shard.Raft().Removed(); !removed {
		h.ctl.fence(nr.Fenced)
		for _, n := range nr.Deleted {
			h.ctl.voterDeleted(n)
		}
	}
	if h.dels = h.ctl.Deletes(nr.Node, h.leased(ctx), h.dels[:0]); len(h.dels) == 0 {
		return
	}
	if self {
		h.deleted(ctx, h.dels, out)
		return
	}
	a := core.Action{Kind: core.ActNetSend, Peer: from, Reply: true}
	if EncodeDelete(ctx.Pool, h.group, h.dels, &a.Msg) == nil {
		out.Actions = append(out.Actions, a)
	}
}

// sendDisks answers a node's report with the membership: each committed disk not gone that its
// node's last report opened, at the loop that report names for it, so the node learns its own
// disks' IDs and its replicas the loops, sizes and fills of their members, and the pools' grants.
// It is sent only while the leader's lease runs, as deletes are: a leader cut off from its group
// keeps its Control until it hears of a later term, and its older shard map could place, on a node
// that restarted and so knows no newer map, a replica a delete since removed.
func (h *CtlHost) sendDisks(ctx *core.Context, to core.NodeID, out *CtlHostOutput) {
	h.ctl.Membership(lease.Now(ctx), &h.member, func(d *DiskEntry) (core.NodeID, bool) {
		i, ok := slices.BinarySearchFunc(h.nodes, d.Node, func(n heardNode, id uint32) int { return cmp.Compare(n.at.Node, id) })
		if !ok {
			return core.NodeID{}, false
		}
		j := slices.IndexFunc(h.nodes[i].loops, func(l diskLoop) bool { return l.log == d.Log })
		if j < 0 {
			return core.NodeID{}, false
		}
		return core.NodeID{Node: d.Node, Loop: h.nodes[i].loops[j].loop}, true
	})
	h.member.Addrs = h.nodeAddrs(h.member.Addrs[:0])
	h.member.Voters = h.ctl.VoterAddrs(h.member.Voters[:0])
	a := core.Action{Kind: core.ActNetSend, Peer: to, Reply: true}
	err := EncodeDisks(ctx.Pool, h.group, &h.member, &a.Msg)
	if err == nil {
		out.Actions = append(out.Actions, a)
	} else if !h.unsent {
		out.Errs = append(out.Errs, fmt.Errorf("meta: a membership answer was not sent: %w", err))
	}
	h.unsent = err != nil
}

// nodeAddrs appends each node with a disk not gone, in order, at the address its last report named. They are not
// committed: every voter hears every storage node's reports, and no disk is in a membership before its node reported.
func (h *CtlHost) nodeAddrs(dst []NodeAddr) []NodeAddr {
	h.ctl.EachDisk(func(d DiskEntry) {
		if d.Gone {
			return
		}
		i, ok := slices.BinarySearchFunc(dst, d.Node, func(a NodeAddr, n uint32) int { return cmp.Compare(a.Node, n) })
		if ok {
			return
		}
		a := NodeAddr{Node: d.Node}
		if j, ok := slices.BinarySearchFunc(h.nodes, d.Node, func(n heardNode, id uint32) int { return cmp.Compare(n.at.Node, id) }); ok {
			a.Addr = h.nodes[j].addr
		}
		dst = slices.Insert(dst, i, a)
	})
	return dst
}
