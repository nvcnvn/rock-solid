package meta

import (
	"errors"
	"fmt"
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
// new log ID (LostLogFenced in models/voters). It asks every voter it was given and every member
// of the newest configuration an answer names, again every AskInterval, and keeps each one's
// newest answer: an answer holds every record made before the ask, as records go only with their
// log, so answers taken at different times decide as one taken at once would. Once every one
// answered, it starts if no answer holding a log names it or a voter whose answer holds none, whose
// records went with its log; one naming it fences it for good (ErrVoterFenced); one naming a voter with
// no log waits, as that voter may yet start and answer with its log. It answers a peer's ask that
// it holds no log, and fences that peer's other logs in its first records.
type CtlAsk struct {
	group   uint64
	self    uint32
	log     uint64
	voters  []uint32
	answers []nodeAnswer
	index   uint64
	fences  records
	askAt   core.Tick
	ok      bool
	err     error
	// plant.lostLogRejoins is the voters model's neg-lost-log-rejoins: the voter starts without asking.
	plant struct{ lostLogRejoins bool }
}

type nodeAnswer struct {
	node uint32
	voterAnswer
}

// NewCtlAsk is voter self of group, with no log, asking voters before it makes log.
func NewCtlAsk(group uint64, self uint32, log uint64, voters []uint32) *CtlAsk {
	a := &CtlAsk{group: group, self: self, log: log}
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

// Waiting appends the voters whose answer the ask still lacks, or whose answer holds no log while
// one holding a log names them.
func (a *CtlAsk) Waiting(dst []uint32) []uint32 {
	for _, v := range a.voters {
		if x := a.answer(v); x == nil || !x.logged && a.named(v) {
			dst = append(dst, v)
		}
	}
	return dst
}

// OnEvent takes an answer, a peer's ask or a timer; once decided it drops every message.
func (a *CtlAsk) OnEvent(ctx *core.Context, ev *core.Event, out *CtlHostOutput) {
	if ev.Kind == core.EvNetRecv {
		if !a.ok && a.err == nil {
			a.recv(ctx, ev, out)
		}
		free(ctx, &ev.Msg)
		return
	}
	if a.ok || a.err != nil || ctx.Now < a.askAt {
		return
	}
	a.askAt = ctx.Now + AskInterval
	out.Actions = append(out.Actions, core.Action{Kind: core.ActSetTimer, Timer: AskTimer, At: a.askAt})
	for _, v := range a.voters {
		act := core.Action{Kind: core.ActNetSend, Peer: core.NodeID{Node: v}}
		if encodeVoterAsk(ctx.Pool, a.group, a.log, &act.Msg) == nil {
			out.Actions = append(out.Actions, act)
		}
	}
	a.decide()
}

func (a *CtlAsk) recv(ctx *core.Context, ev *core.Event, out *CtlHostOutput) {
	group, kind, _, ok := Peek(&ev.Msg)
	switch {
	case !ok || group != a.group:
	case kind == KindVoterAsk:
		log, err := decodeVoterAsk(ctx.Pool, &ev.Msg)
		if err != nil {
			return
		}
		a.fences.peer(ev.Peer.Node).log = log
		act := core.Action{Kind: core.ActNetSend, Peer: ev.Peer, Reply: true}
		if encodeVoterAnswer(ctx.Pool, a.group, &voterAnswer{}, &act.Msg) == nil {
			out.Actions = append(out.Actions, act)
		}
	case kind == KindVoterAnswer:
		var ans voterAnswer
		if decodeVoterAnswer(ctx.Pool, &ev.Msg, &ans) != nil || !slices.Contains(a.voters, ev.Peer.Node) {
			return
		}
		if x := a.answer(ev.Peer.Node); x != nil {
			x.voterAnswer = ans
		} else {
			a.answers = append(a.answers, nodeAnswer{node: ev.Peer.Node, voterAnswer: ans})
		}
		if ans.logged && ans.index > a.index {
			a.index = ans.index
			a.wait(ans.members)
		}
		a.decide()
	}
}

func (a *CtlAsk) answer(node uint32) *nodeAnswer {
	if i := slices.IndexFunc(a.answers, func(x nodeAnswer) bool { return x.node == node }); i >= 0 {
		return &a.answers[i]
	}
	return nil
}

// named reports whether an answer holding a log names node.
func (a *CtlAsk) named(node uint32) bool {
	return slices.ContainsFunc(a.answers, func(x nodeAnswer) bool { return x.logged && slices.Contains(x.heard, node) })
}

func (a *CtlAsk) decide() {
	if a.plant.lostLogRejoins {
		a.ok = true
		return
	}
	for _, v := range a.voters {
		if a.answer(v) == nil {
			return
		}
	}
	for _, x := range a.answers {
		if x.logged && slices.Contains(x.heard, a.self) {
			a.err = fmt.Errorf("voter %d's log is gone and node %d recorded it: %w", a.self, x.node, ErrVoterFenced)
			return
		}
	}
	for _, x := range a.answers {
		if !x.logged && a.named(x.node) {
			return
		}
	}
	a.ok = true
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
