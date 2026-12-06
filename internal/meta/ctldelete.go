package meta

import (
	"encoding/binary"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

// A removed control-plane voter told to delete itself first asks the voters it knows afresh which
// voters each recorded or holds fenced (KindHolds, a round), and each running voter answers from
// its durable records and applied state (KindHoldsAnswer, an ask's answer). It deletes itself only
// once each voter it recorded or holds fenced, and that no answer holds deleted, is held by another
// answer of the round too (DeleteRecorded in models/voters): a voter only it recorded could lose its
// log and start again once it is gone. A holder's report can predate the loss of its log, an answer
// cannot. Once its deletion is durable it tells them (KindDeleted), and the leader commits it
// deleted.
const (
	KindHolds       byte = 0x5b
	KindHoldsAnswer byte = 0x5c
	KindDeleted     byte = 0x5d
)

// holdsCheck is a deletion waiting on its fresh answers: the round asked, 0 before a delete, and
// the answers of that round.
type holdsCheck struct {
	round   uint64
	answers []nodeAnswer
}

func decodeHolds(pool core.BufPool, msg *core.Msg) (uint64, error) {
	b, err := untokened(pool, KindHolds, msg)
	if err != nil {
		return 0, err
	}
	d := decoder{b: b}
	round := d.uvarint()
	if d.bad || len(d.b) != 0 {
		return 0, ErrMalformed
	}
	return round, nil
}

// deleted, when refs name the replica and it learned its removal, asks a new round of the voters it
// knows, and deletes the replica once their answers hold its records.
func (h *CtlHost) deleted(ctx *core.Context, refs []ReplicaRef, out *CtlHostOutput) {
	if removed, _ := h.shard.Raft().Removed(); !removed || h.deletion.Deleted || !slices.Contains(refs, ReplicaRef{Group: h.group, ID: h.id}) {
		return
	}
	if h.plant.deleteOnPlan {
		h.deleteSelf(ctx, out)
		return
	}
	h.del.round++
	h.del.answers = h.del.answers[:0]
	for _, to := range h.peers() {
		a := core.Action{Kind: core.ActNetSend, Peer: to}
		if encodeBody(ctx.Pool, h.group, KindHolds, 0, binary.AppendUvarint(nil, h.del.round), &a.Msg) == nil {
			out.Actions = append(out.Actions, a)
		}
	}
	h.deleteIfHeld(ctx, out)
}

// peers are the other voters of the configuration the replica applied, joint halves and learners
// included.
func (h *CtlHost) peers() []core.NodeID {
	_, cs := h.shard.Applied()
	var to []core.NodeID
	for _, ids := range [...][]uint64{cs.Voters, cs.VotersOutgoing, cs.Learners, cs.LearnersNext} {
		for _, id := range ids {
			if at, ok := h.shard.Raft().Node(id); ok && id != h.id && !slices.Contains(to, at) {
				to = append(to, at)
			}
		}
	}
	return to
}

// holdsAsked answers a deleting voter with the voters the host durably recorded acting on a message
// of and its applied voter sets.
func (h *CtlHost) holdsAsked(ctx *core.Context, ev *core.Event, out *CtlHostOutput) {
	round, err := decodeHolds(ctx.Pool, &ev.Msg)
	if err != nil {
		return
	}
	a := voterAnswer{logged: true, round: round}
	if a.voterSets, err = h.appliedVoters(); err != nil {
		h.fail(err, out)
		return
	}
	a.heard = h.recs.heardRecords(nil)
	act := core.Action{Kind: core.ActNetSend, Peer: ev.Peer, Reply: true}
	if encodeAnswer(ctx.Pool, h.group, KindHoldsAnswer, &a, &act.Msg) == nil {
		out.Actions = append(out.Actions, act)
	}
}

// holdsAnswered takes an answer of the deletion's round.
func (h *CtlHost) holdsAnswered(ctx *core.Context, ev *core.Event, out *CtlHostOutput) {
	var a voterAnswer
	if h.del.round == 0 || decodeAnswer(ctx.Pool, KindHoldsAnswer, &ev.Msg, &a) != nil || a.round != h.del.round {
		return
	}
	if i := slices.IndexFunc(h.del.answers, func(x nodeAnswer) bool { return x.node == ev.Peer.Node }); i >= 0 {
		h.del.answers[i].voterAnswer = a
	} else {
		h.del.answers = append(h.del.answers, nodeAnswer{node: ev.Peer.Node, voterAnswer: a})
	}
	h.deleteIfHeld(ctx, out)
}

// deleteIfHeld deletes the replica once, for each voter it durably recorded or its applied state
// holds fenced, but itself and those held deleted, an answer of the round holds it too: it names
// it heard or fenced (RecordedElsewhere in models/voters).
func (h *CtlHost) deleteIfHeld(ctx *core.Context, out *CtlHostOutput) {
	own, err := h.appliedVoters()
	if err != nil {
		h.fail(err, out)
		return
	}
	self, _ := h.shard.Raft().Node(h.id)
	deleted := func(x uint32) bool {
		return !h.plant.waitOnDeleted && (slices.Contains(own.deleted, x) || slices.ContainsFunc(h.del.answers, func(a nodeAnswer) bool { return slices.Contains(a.deleted, x) }))
	}
	held := func(x uint32) bool {
		return x == self.Node || deleted(x) || slices.ContainsFunc(h.del.answers, func(a nodeAnswer) bool {
			return !deleted(a.node) && (slices.Contains(a.heard, x) || slices.Contains(a.fenced, x))
		})
	}
	for _, x := range append(h.recs.heardRecords(nil), own.fenced...) {
		if !held(x) {
			return
		}
	}
	h.deleteSelf(ctx, out)
}

// deleteSelf stops the replica and writes the round recording its deletion; the host tells the
// voters it knows and stops for good once that round is durable.
func (h *CtlHost) deleteSelf(ctx *core.Context, out *CtlHostOutput) {
	h.ctl, h.starting, h.admins = nil, h.starting[:0], h.admins[:0]
	h.deletion = raftshard.Round{HardState: h.shard.log.HardState(), Removed: true, Deleted: true}
	h.fail(h.disk.Write(ctx, ctlOwner, deletionRound, &h.deletion, &h.lout), out)
}

// tellDeleted tells the voters the replica knows that its deletion is durable.
func (h *CtlHost) tellDeleted(ctx *core.Context, out *CtlHostOutput) {
	for _, to := range h.peers() {
		a := core.Action{Kind: core.ActNetSend, Peer: to}
		if encodeBody(ctx.Pool, h.group, KindDeleted, 0, nil, &a.Msg) == nil {
			out.Actions = append(out.Actions, a)
		}
	}
}

// voterDeleted records durably that the voter on node, which its applied configuration does not
// name, told it its deletion is durable; its reports carry the record to the leader's Control,
// which commits the voter deleted, whichever voter leads.
func (h *CtlHost) voterDeleted(ctx *core.Context, node uint32, out *CtlHostOutput) {
	_, cs := h.shard.Applied()
	for _, id := range slices.Concat(cs.Voters, cs.VotersOutgoing) {
		if at, ok := h.shard.Raft().Node(id); !ok || at.Node == node {
			return
		}
	}
	if p := h.recs.peer(node); !p.deleted {
		p.deleted, p.ver = true, 0
		h.fail(h.writeRecords(ctx), out)
	}
}

// heardRecords appends the peers the host durably recorded acting on a message of.
func (r *records) heardRecords(dst []uint32) []uint32 {
	for _, p := range r.peers {
		if p.heard && p.durableIn(r) {
			dst = append(dst, p.node)
		}
	}
	return dst
}

// deletedRecords appends the peers that durably told the host their deletion is durable.
func (r *records) deletedRecords(dst []uint32) []uint32 {
	for _, p := range r.peers {
		if p.deleted && p.durableIn(r) {
			dst = append(dst, p.node)
		}
	}
	return dst
}
