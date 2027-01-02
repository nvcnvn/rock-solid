package meta

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// AskTimer is the timer a CtlAsk asks its peers again on, every AskInterval.
const (
	AskTimer    core.TimerID = 0x6361736b
	AskInterval core.Tick    = 500_000
)

// ErrVoterFenced reports a voter with no log that a peer holding a log heard: the lost log may have
// voted or taken entries, so the voter never starts under its ID again.
var ErrVoterFenced = errors.New("meta: a peer holding a log acted on this voter's lost log, which may have voted; only Replace a control-plane voter brings its node back")

// CtlAsk is a control-plane voter that found no log asking its peers before it makes one under a
// new log ID (LostLogFenced and AskRounds in models/voters). It asks in rounds: every voter it was
// given, every member of the newest configuration an answer names and every voter a logged answer
// names, again every AskInterval,
// takes one answer of each per round, and asks the next round on the next interval once one is
// full. It starts on a full round whose voters answering with no log are those of the round
// before, if no answer holding a log names it or one of them: a peer's records of a voter go with
// that voter's lost log, so its no-log answer stands only if no one recorded it, and a logged
// answer of this round came after every no-log answer of the last, so it holds every record of
// those lost logs. An answer of one round alone can predate its peer's record of a voter whose
// log is lost after. Any full round with an answer holding a log that names it fences it for good
// (ErrVoterFenced), as does any answer whose applied state holds it fenced; one holding it deleted
// refuses it as well (ErrDeleted). A voter a logged answer of the round holds fenced counts as
// answering with no log, one held deleted as answering with a log, each naming nobody, so neither's
// process need run (Ans in models/voters). It answers a peer's ask that it holds no log, and
// fences that peer's other logs in its first records.
type CtlAsk struct {
	group   uint64
	self    uint32
	log     uint64
	voters  []uint32
	round   uint64
	answers []nodeAnswer
	// sends counts this round's asks; nologs and named are the voters of the last full round that
	// answered with no log and those of them an answer holding a log named, full whether one was.
	sends  int
	nologs []uint32
	named  []uint32
	full   bool
	index  uint64
	fences records
	askAt  core.Tick
	ok     bool
	err    error
	// plant.lostLogRejoins is the voters model's neg-lost-log-rejoins: the voter starts without
	// asking; plant.newestAnswers its neg-ask-newest: it keeps each voter's newest answer, of any
	// round, and starts on any full set.
	plant struct{ lostLogRejoins, newestAnswers bool }
}

type nodeAnswer struct {
	node uint32
	voterAnswer
}

// NewCtlAsk is voter self of group, with no log, asking voters before it makes log.
func NewCtlAsk(group uint64, self uint32, log uint64, voters []uint32) *CtlAsk {
	a := &CtlAsk{group: group, self: self, log: log, round: 1}
	a.wait(voters)
	return a
}

func (a *CtlAsk) wait(nodes []uint32) {
	for _, n := range nodes {
		if n != a.self && !slices.Contains(a.voters, n) {
			a.voters = append(a.voters, n)
		}
	}
}

// Done reports whether the voter may make its log, or why it may not.
func (a *CtlAsk) Done() (bool, error) { return a.ok, a.err }

// Waiting appends Silent's voters, then those of Named's not among them.
func (a *CtlAsk) Waiting(dst []uint32) []uint32 {
	n := len(dst)
	dst = a.Silent(dst)
	for _, v := range a.named {
		if !slices.Contains(dst[n:], v) {
			dst = append(dst, v)
		}
	}
	return dst
}

// Silent appends the voters whose answer this round lacks, once it was asked again or is the first.
func (a *CtlAsk) Silent(dst []uint32) []uint32 {
	if a.round > 1 && a.sends < 2 {
		return dst
	}
	for _, v := range a.voters {
		if f, d := a.held(v); a.answer(v) == nil && !f && !d {
			dst = append(dst, v)
		}
	}
	return dst
}

// Named appends the voters of the last full round that answered with no log while one holding a
// log named them.
func (a *CtlAsk) Named(dst []uint32) []uint32 { return append(dst, a.named...) }

// OnEvent takes an answer, a peer's ask or a timer. Asking, fenced or started, it answers a node's
// message that it knows no leader, as a voter that knows none does, so the node moves to its next
// voter at once rather than waiting MoveAfter while its disks go silent at the leader; fenced, it
// refuses an admin request with its error instead, as it never starts. Fenced, it answers an ask
// with no log as before; started, it drops every other message, as its owner hands it events then
// only once its format failed.
func (a *CtlAsk) OnEvent(ctx *core.Context, ev *core.Event, out *CtlHostOutput) {
	if ev.Kind == core.EvNetRecv {
		switch group, kind, _, ok := Peek(&ev.Msg); {
		case !a.ok:
			a.recv(ctx, ev, out)
		case ok && group == a.group && nodeKind(kind):
			noLeader(ctx, a.group, ev.Peer, out)
		}
		free(ctx, &ev.Msg)
		return
	}
	if a.ok || a.err != nil || ctx.Now < a.askAt {
		return
	}
	a.askAt = ctx.Now + AskInterval
	a.sends++
	out.Actions = append(out.Actions, core.Action{Kind: core.ActSetTimer, Timer: AskTimer, At: a.askAt})
	for _, v := range a.voters {
		act := core.Action{Kind: core.ActNetSend, Peer: core.NodeID{Node: v}}
		if encodeVoterAsk(ctx.Pool, a.group, a.log, a.round, &act.Msg) == nil {
			out.Actions = append(out.Actions, act)
		}
	}
	a.decide()
}

func (a *CtlAsk) recv(ctx *core.Context, ev *core.Event, out *CtlHostOutput) {
	group, kind, token, ok := Peek(&ev.Msg)
	switch {
	case !ok || group != a.group:
	case kind == KindVoterAsk:
		log, round, err := decodeVoterAsk(ctx.Pool, &ev.Msg)
		if err != nil {
			return
		}
		a.fences.peer(ev.Peer.Node).log = log
		act := core.Action{Kind: core.ActNetSend, Peer: ev.Peer, Reply: true}
		if encodeVoterAnswer(ctx.Pool, a.group, &voterAnswer{round: round}, &act.Msg) == nil {
			out.Actions = append(out.Actions, act)
		}
	case kind == KindAdmin && errors.Is(a.err, ErrVoterFenced):
		act := core.Action{Kind: core.ActNetSend, Peer: ev.Peer, Reply: true}
		if EncodeAdminAnswer(ctx.Pool, a.group, token, &AdminAnswer{Refused: a.err.Error()}, &act.Msg) == nil {
			out.Actions = append(out.Actions, act)
		}
	case nodeKind(kind):
		noLeader(ctx, a.group, ev.Peer, out)
	case kind == KindVoterAnswer && a.err == nil:
		var ans voterAnswer
		if decodeVoterAnswer(ctx.Pool, &ev.Msg, &ans) != nil || ans.round != a.round && !a.plant.newestAnswers || !slices.Contains(a.voters, ev.Peer.Node) {
			return
		}
		if x := a.answer(ev.Peer.Node); x != nil {
			x.voterAnswer = ans
		} else {
			a.answers = append(a.answers, nodeAnswer{node: ev.Peer.Node, voterAnswer: ans})
		}
		switch {
		case !ans.logged:
		case slices.Contains(ans.fenced, a.self):
			a.err = fmt.Errorf("voter %d's applied state holds voter %d fenced: %w", ev.Peer.Node, a.self, ErrVoterFenced)
			return
		case slices.Contains(ans.deleted, a.self):
			a.err = fmt.Errorf("voter %d's applied state holds voter %d deleted: %w", ev.Peer.Node, a.self, ErrDeleted)
			return
		default:
			a.wait(ans.heard)
			if ans.index > a.index {
				a.index = ans.index
				a.wait(ans.members)
			}
		}
		a.decide()
	}
}

// nodeKind reports whether kind is a message a storage node or the admin command sends a voter.
func nodeKind(kind byte) bool {
	return kind == KindNodeReport || kind == KindSessionFetch || kind == KindTableFetch || kind == KindSessionStart || kind == KindAdmin || kind == KindSessionBeat
}

// noLeader answers peer, on the connection its message came in on, that this voter knows no leader.
func noLeader(ctx *core.Context, group uint64, peer core.NodeID, out *CtlHostOutput) {
	act := core.Action{Kind: core.ActNetSend, Peer: peer, Reply: true}
	if EncodeLeader(ctx.Pool, group, core.NodeID{}, false, netip.AddrPort{}, &act.Msg) == nil {
		out.Actions = append(out.Actions, act)
	}
}

// held reports whether a logged answer of this round holds node fenced, or deleted: the first
// counts as an answer with no log, the second as one with a log, each naming nobody, as the model's
// Ans(p, r) of a voter that lost its log or was deleted.
func (a *CtlAsk) held(node uint32) (fenced, deleted bool) {
	for _, x := range a.answers {
		if x.logged {
			fenced = fenced || slices.Contains(x.fenced, node)
			deleted = deleted || slices.Contains(x.deleted, node)
		}
	}
	return fenced, deleted && !fenced
}

func (a *CtlAsk) answer(node uint32) *nodeAnswer {
	if i := slices.IndexFunc(a.answers, func(x nodeAnswer) bool { return x.node == node }); i >= 0 {
		return &a.answers[i]
	}
	return nil
}

// decide takes a full round: it fences the voter, starts it, or moves to the next round.
func (a *CtlAsk) decide() {
	if a.plant.lostLogRejoins || len(a.voters) == 0 {
		a.ok = true
		return
	}
	var nologs, named []uint32
	for _, v := range a.voters {
		x := a.answer(v)
		fenced, deleted := a.held(v)
		switch {
		case x == nil && !fenced && !deleted:
			return
		case fenced || x != nil && !x.logged && !deleted:
			nologs = append(nologs, v)
		}
	}
	slices.Sort(nologs)
	for _, x := range a.answers {
		if f, d := a.held(x.node); !x.logged || f || d {
			continue
		}
		if slices.Contains(x.heard, a.self) {
			a.err = fmt.Errorf("voter %d's log is gone and node %d recorded it: %w", a.self, x.node, ErrVoterFenced)
			return
		}
		for _, n := range x.heard {
			if slices.Contains(nologs, n) && !slices.Contains(named, n) {
				named = append(named, n)
			}
		}
	}
	same := a.full && slices.Equal(nologs, a.nologs) || a.plant.newestAnswers
	a.nologs, a.named, a.full = nologs, named, true
	if same && len(named) == 0 {
		a.ok = true
		return
	}
	a.round++
	a.sends = 0
	if !a.plant.newestAnswers {
		a.answers = a.answers[:0]
	}
}

// Format starts the voter's host on a new disk of geometry g under the ask's log, its first
// records fencing the logs of the peers whose asks it answered.
func (a *CtlAsk) Format(ctx *core.Context, cfg Config, lc disklog.Config, g disklog.Geometry, out *CtlHostOutput) (*CtlHost, error) {
	h, err := FormatCtlHost(ctx, cfg, lc, disklog.Superblock{LogID: a.log, Geometry: g}, out)
	if err != nil {
		return nil, err
	}
	h.recs.peers = a.fences.peers
	h.fail(h.writeRecords(ctx), out)
	h.after(ctx, out)
	return h, nil
}
