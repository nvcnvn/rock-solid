package meta

import (
	"math"
	"slices"

	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

// A voter records each peer's log durably before it acts on the peer's first message under it,
// and drops any message under another log (LostLogFenced in models/voters). Its records go to its
// disk log as entries of an owner of their own, each the whole set at index 1 with its version for
// term, so each replaces the one before; a hard state of term 1 and commit 0 keeps that entry in a
// checkpoint's rewrite, which leaves every older round dead. A log an older release wrote holds
// one entry per version at increasing indexes, the last one current.
const recordsOwner = 2

// peerRecordBytes is a record's encoding: node, log ID, flags (recordHeard, recordDeleted).
const peerRecordBytes = 4 + 8 + 1

const (
	recordHeard byte = 1 << iota
	recordDeleted
)

// peerLog is a voter's record of a peer: the log whose messages it takes, 0 once the peer asked
// with no log after the voter heard it, whether it acted on a message of the peer (heard), and
// whether the peer told it its deletion is durable, or, in a deleted voter's record of its own
// node, whether an answer held it deleted; ver is the entry holding it, 0 while no write holds it
// yet.
type peerLog struct {
	node    uint32
	log     uint64
	heard   bool
	deleted bool
	ver     uint64
}

// records is a voter's peer records and the asks waiting for theirs to be durable.
type records struct {
	st    *raftshard.Storage
	peers []peerLog
	// durable is the newest entry on disk; flight is set while one is going out in round.
	durable uint64
	flight  bool
	ent     [1]raftpb.Entry
	round   raftshard.Round
	asks    []voterAsk
	// Foreign counts the messages dropped for naming a log other than the one recorded, or no log.
	Foreign uint64
}

// voterAsk is a peer's ask waiting for its answer: the round to answer.
type voterAsk struct {
	at    core.NodeID
	round uint64
}

func (r *records) peer(node uint32) *peerLog {
	i, ok := slices.BinarySearchFunc(r.peers, node, func(p peerLog, n uint32) int { return int(int64(p.node) - int64(n)) })
	if !ok {
		r.peers = slices.Insert(r.peers, i, peerLog{node: node})
	}
	return &r.peers[i]
}

func (p *peerLog) durableIn(r *records) bool { return p.ver != 0 && p.ver <= r.durable }

// load takes the newest entry a restart replayed, its version the highest of the entries' terms
// and indexes.
func (r *records) load() error {
	last, _ := r.st.LastIndex()
	if last == 0 {
		return nil
	}
	ents, err := r.st.Entries(1, last+1, math.MaxUint64)
	if err != nil {
		return err
	}
	for _, e := range ents {
		last = max(last, e.Term)
	}
	b := ents[len(ents)-1].Data
	if len(b)%peerRecordBytes != 0 {
		return raftshard.ErrBadRound
	}
	for ; len(b) > 0; b = b[peerRecordBytes:] {
		p := peerLog{node: le.Uint32(b), log: le.Uint64(b[4:]), heard: b[12]&recordHeard != 0, deleted: b[12]&recordDeleted != 0, ver: last}
		if b[12] > recordHeard|recordDeleted || len(r.peers) > 0 && r.peers[len(r.peers)-1].node >= p.node {
			r.peers = r.peers[:0]
			return raftshard.ErrBadRound
		}
		r.peers = append(r.peers, p)
	}
	r.durable = last
	return nil
}

// write writes the records once one changed, one entry at a time.
func (h *CtlHost) writeRecords(ctx *core.Context) error {
	r := &h.recs
	if r.flight || !slices.ContainsFunc(r.peers, func(p peerLog) bool { return p.ver == 0 }) {
		return nil
	}
	ver := r.durable + 1
	data := make([]byte, 0, peerRecordBytes*len(r.peers))
	for i := range r.peers {
		p := &r.peers[i]
		if p.ver == 0 {
			p.ver = ver
		}
		var flags byte
		if p.heard {
			flags |= recordHeard
		}
		if p.deleted {
			flags |= recordDeleted
		}
		data = append(le.AppendUint64(le.AppendUint32(data, p.node), p.log), flags)
	}
	r.ent[0] = raftpb.Entry{Index: 1, Term: ver, Data: data}
	r.round = raftshard.Round{Entries: r.ent[:], HardState: raftpb.HardState{Term: 1}}
	r.flight = true
	return h.disk.Write(ctx, recordsOwner, ver, &r.round, &h.lout)
}

// recordsDurable takes the written set into the storage only now: a checkpoint's rewrite of the
// records, sized when it began, reads the storage while it waits for a pool buffer.
func (h *CtlHost) recordsDurable(ctx *core.Context, ver uint64, out *CtlHostOutput) error {
	r := &h.recs
	r.durable, r.flight = ver, false
	r.st.Took(ver)
	r.st.Append(r.ent[:])
	if h.sawDeleted() {
		return ErrDeleted
	}
	h.answerAsks(ctx, out)
	return h.writeRecords(ctx)
}

// heard reports whether the host may act on a frame of its group from a voter, which carries the
// sender's log ID where the group's ID would be, put back here. A frame under the recorded log is
// taken once that record is durable; the first under a log the host holds no record against, or
// only a fence of, is recorded heard and dropped, Raft sending again; one under another log, or
// under none (0, or the group's ID, as a sender that tags no frames sends), is dropped and counted.
// A frame from a voter the applied state holds fenced or deleted is dropped and answered with the
// applied voter sets, on which that voter stops: its lost log came back, its disk reattached.
func (h *CtlHost) heard(ctx *core.Context, ev *core.Event, out *CtlHostOutput) bool {
	if ev.Msg.Len < kindAt {
		return false
	}
	log := le.Uint64(ev.Msg.Body[1:])
	le.PutUint64(ev.Msg.Body[1:], h.group)
	if log == 0 || log == h.group {
		h.recs.Foreign++
		return false
	}
	if h.answerHeld(ctx, ev, out) {
		h.recs.Foreign++
		return false
	}
	p := h.recs.peer(ev.Peer.Node)
	switch {
	case p.log == 0 && !p.heard || p.log == log && !p.heard:
		p.log, p.heard, p.ver = log, true, 0
		h.fail(h.writeRecords(ctx), out)
		return false
	case p.log != log:
		h.recs.Foreign++
		return false
	}
	return p.durableIn(&h.recs)
}

// tag writes the host's log ID in place of the group's into each frame of its group's replicas in
// acts, which only the group's voters exchange; a frame tagged already is left as it is.
func (h *CtlHost) tag(acts []core.Action) {
	if h.disk == nil || h.disk.Log == nil {
		return
	}
	log := h.disk.Log.Superblock().LogID
	for i := range acts {
		m := &acts[i].Msg
		if acts[i].Kind == core.ActNetSend && m.Group() && m.Len > kindAt && m.Body[kindAt] < KindTxn && le.Uint64(m.Body[1:]) == h.group {
			le.PutUint64(m.Body[1:], log)
		}
	}
}

// voterAsked takes a peer's ask: the peer has no log and makes one under the log the ask names.
// Its record is fenced to that log, or to none if the host heard the peer, whose lost log may
// have voted, and the answer goes once that is durable.
func (h *CtlHost) voterAsked(ctx *core.Context, ev *core.Event, out *CtlHostOutput) {
	log, round, err := decodeVoterAsk(ctx.Pool, &ev.Msg)
	if err != nil {
		return
	}
	p := h.recs.peer(ev.Peer.Node)
	if p.heard {
		log = 0
	}
	if p.log != log {
		p.log, p.ver = log, 0
		h.fail(h.writeRecords(ctx), out)
	}
	if i := slices.IndexFunc(h.recs.asks, func(a voterAsk) bool { return a.at == ev.Peer }); i >= 0 {
		h.recs.asks[i].round = round
	} else {
		h.recs.asks = append(h.recs.asks, voterAsk{at: ev.Peer, round: round})
	}
	h.answerAsks(ctx, out)
}

// answerAsks answers each ask whose fence is durable. It names the peers it heard but those its
// applied state holds fenced, the asker apart, whose hold on later starts the fence ended (Names in
// models/voters).
func (h *CtlHost) answerAsks(ctx *core.Context, out *CtlHostOutput) {
	if h.shard == nil || len(h.recs.asks) == 0 {
		return
	}
	var a voterAnswer
	a.logged = true
	var err error
	if a.voterSets, err = h.appliedVoters(); err != nil {
		h.fail(err, out)
		return
	}
	var cs raftpb.ConfState
	a.index, cs = h.shard.Applied()
	for _, ids := range [...][]uint64{cs.Voters, cs.Learners, cs.VotersOutgoing, cs.LearnersNext} {
		for _, id := range ids {
			if at, ok := h.shard.Raft().Node(id); ok && !slices.Contains(a.members, at.Node) {
				a.members = append(a.members, at.Node)
			}
		}
	}
	h.recs.asks = slices.DeleteFunc(h.recs.asks, func(ask voterAsk) bool {
		if !h.recs.peer(ask.at.Node).durableIn(&h.recs) {
			return false
		}
		a.round, a.heard = ask.round, a.heard[:0]
		for _, p := range h.recs.peers {
			_, fenced := slices.BinarySearch(a.fenced, p.node)
			cleared := fenced || h.plant.removedClears && !slices.Contains(a.members, p.node)
			if p.heard && (!cleared || p.node == ask.at.Node) {
				a.heard = append(a.heard, p.node)
			}
		}
		act := core.Action{Kind: core.ActNetSend, Peer: ask.at, Reply: true}
		if encodeVoterAnswer(ctx.Pool, h.group, &a, &act.Msg) == nil {
			out.Actions = append(out.Actions, act)
		}
		return true
	})
}
