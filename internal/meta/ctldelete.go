package meta

import (
	"encoding/binary"
	"fmt"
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

// holdsCheck is a deletion waiting on its fresh answers: the round asked, 0 before a delete, when
// it began, and the answers of that round; durable once the deletion is, the host then telling its
// peers until an answer holds it deleted.
type holdsCheck struct {
	round   uint64
	at      core.Tick
	answers []nodeAnswer
	durable bool
}

func decodeHolds(pool core.BufPool, msg *core.Msg) (uint64, error) {
	b, err := untokened(pool, KindHolds, msg)
	if err != nil {
		return 0, err
	}
	d := decoder{b: b}
	round := d.uvarint()
	if d.bad {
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
	if h.del.round == 0 || ctx.Now-h.del.at >= 2*reportInterval {
		h.del.round, h.del.at, h.del.answers = h.del.round+1, ctx.Now, h.del.answers[:0]
	}
	h.askHolds(ctx, out)
	h.deleteIfHeld(ctx, out)
}

// held is ErrVoterFenced or ErrDeleted when sets hold the host's own node fenced or deleted: a
// running voter is neither unless its lost log came back.
func (h *CtlHost) held(sets *voterSets) error {
	self, _ := h.shard.Raft().Node(h.id)
	switch {
	case h.plant.restoredRuns:
	case slices.Contains(sets.deleted, self.Node):
		return fmt.Errorf("meta: the group holds voter %d deleted: %w", self.Node, ErrDeleted)
	case slices.Contains(sets.fenced, self.Node):
		return fmt.Errorf("meta: the group holds voter %d fenced: its lost log came back: %w", self.Node, ErrVoterFenced)
	}
	return nil
}

// answerHeld answers a frame from a voter the applied state holds fenced or deleted, round 0, with
// the applied voter sets, and reports whether it did.
func (h *CtlHost) answerHeld(ctx *core.Context, ev *core.Event, out *CtlHostOutput) bool {
	sets, err := h.appliedVoters()
	if err != nil || h.plant.restoredRuns || !slices.Contains(sets.fenced, ev.Peer.Node) && !slices.Contains(sets.deleted, ev.Peer.Node) {
		h.fail(err, out)
		return false
	}
	removed, _ := h.shard.Raft().Removed()
	a := voterAnswer{logged: !removed, voterSets: sets}
	act := core.Action{Kind: core.ActNetSend, Peer: ev.Peer, Reply: true}
	if encodeAnswer(ctx.Pool, h.group, KindHoldsAnswer, &a, &act.Msg) == nil {
		out.Actions = append(out.Actions, act)
	}
	return true
}

// askHolds asks the voters the replica knows the deletion's round.
func (h *CtlHost) askHolds(ctx *core.Context, out *CtlHostOutput) {
	for _, to := range h.peers() {
		a := core.Action{Kind: core.ActNetSend, Peer: to}
		if encodeBody(ctx.Pool, h.group, KindHolds, 0, binary.AppendUvarint(nil, h.del.round), &a.Msg) == nil {
			out.Actions = append(out.Actions, a)
		}
	}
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
// of and its applied voter sets; a removed host answers as holding no log, as it holds no record
// for another deletion (RecordedElsewhere's ~out[q] in models/voters).
func (h *CtlHost) holdsAsked(ctx *core.Context, ev *core.Event, out *CtlHostOutput) {
	round, err := decodeHolds(ctx.Pool, &ev.Msg)
	if err != nil {
		return
	}
	removed, _ := h.shard.Raft().Removed()
	a := voterAnswer{logged: !removed, round: round}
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

// holdsAnswered takes an answer of the deletion's round; the host stops on any answer holding it
// fenced or deleted.
func (h *CtlHost) holdsAnswered(ctx *core.Context, ev *core.Event, out *CtlHostOutput) {
	var a voterAnswer
	if decodeAnswer(ctx.Pool, KindHoldsAnswer, &ev.Msg, &a) != nil {
		return
	}
	if err := h.held(&a.voterSets); err != nil {
		h.fail(err, out)
		return
	}
	if h.del.round == 0 || a.round != h.del.round {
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
	unheld, err := h.unheld(nil)
	if err != nil {
		h.fail(err, out)
		return
	}
	if len(unheld) == 0 {
		h.deleteSelf(ctx, out)
	}
}

// unheld appends the voters the replica durably recorded or its applied state holds fenced that
// no answer of the round holds, but itself and those held deleted.
func (h *CtlHost) unheld(dst []uint32) ([]uint32, error) {
	own, err := h.appliedVoters()
	if err != nil {
		return dst, err
	}
	self, _ := h.shard.Raft().Node(h.id)
	deleted := func(x uint32) bool {
		return !h.plant.waitOnDeleted && (slices.Contains(own.deleted, x) || slices.ContainsFunc(h.del.answers, func(a nodeAnswer) bool { return slices.Contains(a.deleted, x) }))
	}
	held := func(x uint32) bool {
		return x == self.Node || deleted(x) || slices.ContainsFunc(h.del.answers, func(a nodeAnswer) bool {
			return a.logged && !deleted(a.node) && (slices.Contains(a.heard, x) || slices.Contains(a.fenced, x))
		})
	}
	for _, x := range append(h.recs.heardRecords(nil), own.fenced...) {
		if !held(x) && !slices.Contains(dst, x) {
			dst = append(dst, x)
		}
	}
	return dst, nil
}

// VoterDeletion is a replica's deletion once a plan removed it: Removed, the Round it asks, 0
// before one, the voters that Answered that round, the records no answer holds yet (Unheld), and
// whether its deletion is Durable.
type VoterDeletion struct {
	Removed  bool
	Round    uint64
	Answered []uint32
	Unheld   []uint32
	Durable  bool
}

// Deletion fills d with the replica's deletion, reusing its slices; it fails only if the applied
// voter sets do not decode, on which the host halts too.
func (h *CtlHost) Deletion(d *VoterDeletion) error {
	*d = VoterDeletion{Answered: d.Answered[:0], Unheld: d.Unheld[:0]}
	if h.shard == nil {
		return nil
	}
	if d.Removed, _ = h.shard.Raft().Removed(); !d.Removed {
		return nil
	}
	d.Round, d.Durable = h.del.round, h.del.durable
	for _, a := range h.del.answers {
		d.Answered = append(d.Answered, a.node)
	}
	if h.deletion.Deleted || h.del.round == 0 {
		return nil
	}
	var err error
	d.Unheld, err = h.unheld(d.Unheld)
	return err
}

// deleteSelf stops the replica and writes the round recording its deletion; the host tells the
// voters it knows and stops for good once that round is durable.
func (h *CtlHost) deleteSelf(ctx *core.Context, out *CtlHostOutput) {
	h.ctl, h.starting, h.admins = nil, h.starting[:0], h.admins[:0]
	h.deletion = raftshard.Round{HardState: h.shard.log.HardState(), Removed: true, Deleted: true}
	h.fail(h.disk.Write(ctx, ctlOwner, deletionRound, &h.deletion, &h.lout), out)
}

// tellDeleted tells the voters the replica knows that its deletion is durable, and asks them a
// round, whose answers carry their applied deleted sets.
func (h *CtlHost) tellDeleted(ctx *core.Context, out *CtlHostOutput) {
	for _, to := range h.peers() {
		a := core.Action{Kind: core.ActNetSend, Peer: to}
		if encodeBody(ctx.Pool, h.group, KindDeleted, 0, nil, &a.Msg) == nil {
			out.Actions = append(out.Actions, a)
		}
	}
	h.askHolds(ctx, out)
}

// deletedRecv takes, while the deletion is durable, an answer: once one holds the host deleted, it
// records that durably, as a record of its own node deleted, and stops for good (sawDeleted). It
// drops every other message.
func (h *CtlHost) deletedRecv(ctx *core.Context, ev *core.Event, out *CtlHostOutput) {
	var a voterAnswer
	if group, kind, _, ok := Peek(&ev.Msg); !h.del.durable || !ok || group != h.group || kind != KindHoldsAnswer || decodeAnswer(ctx.Pool, KindHoldsAnswer, &ev.Msg, &a) != nil {
		return
	}
	if self, _ := h.shard.Raft().Node(h.id); slices.Contains(a.deleted, self.Node) {
		if p := h.recs.peer(self.Node); !p.deleted {
			p.deleted, p.ver = true, 0
			h.fail(h.writeRecords(ctx), out)
		}
	}
}

// sawDeleted reports whether the deleted host durably recorded an answer holding it deleted: the
// group committed it deleted, so no voter waits on it again, and it stops at once on every later
// start, though no peer it knows answers any more.
func (h *CtlHost) sawDeleted() bool {
	self, _ := h.shard.Raft().Node(h.id)
	return h.deletion.Deleted && slices.ContainsFunc(h.recs.peers, func(p peerLog) bool { return p.node == self.Node && p.deleted && p.durableIn(&h.recs) })
}

// voterDeleted records durably that the voter sending ev, which it recorded and its applied configuration does not
// name, told it its deletion is durable; its reports carry the record to the leader's Control,
// which commits the voter deleted, whichever voter leads.
func (h *CtlHost) voterDeleted(ctx *core.Context, ev *core.Event, out *CtlHostOutput) {
	node := ev.Peer.Node
	if _, err := untokened(ctx.Pool, KindDeleted, &ev.Msg); err != nil || !slices.ContainsFunc(h.recs.peers, func(p peerLog) bool { return p.node == node && p.log != 0 }) {
		return
	}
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
