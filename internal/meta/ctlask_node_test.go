package meta

import (
	"errors"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// TestAnAskingOrFencedVoterTellsANodeItKnowsNoLeader: a voter with no log, asking, fenced or
// started on an ask whose format then failed (#302), answers each message a storage node or the
// admin command sends a voter, on the connection it came in on, that it knows no leader, so the
// sender moves to its next voter rather than waiting (#240); fenced, it refuses an admin request
// naming the fence, as it never starts. Started, it answers nothing else, sends no ask on a timer
// and frees every message.
func TestAnAskingOrFencedVoterTellsANodeItKnowsNoLeader(t *testing.T) {
	pool := sim.NewPool(1<<20, 0)
	ctx := &core.Context{Pool: pool}
	node := core.NodeID{Node: 4, Loop: 1}
	sends := map[string]func(m *core.Msg) error{
		"report":        func(m *core.Msg) error { return EncodeNodeReport(ctx.Pool, hostGroup, &NodeReport{Node: 4}, m) },
		"session fetch": func(m *core.Msg) error { return EncodeSessionFetch(ctx.Pool, hostGroup, 7, m) },
		"table fetch":   func(m *core.Msg) error { return EncodeTableFetch(ctx.Pool, hostGroup, m) },
		"session start": func(m *core.Msg) error { return EncodeSessionStart(ctx.Pool, hostGroup, 7, m) },
		"session beat":  func(m *core.Msg) error { return EncodeSessionBeat(ctx.Pool, hostGroup, &SessionBeat{Session: 1}, m) },
		"admin":         func(m *core.Msg) error { return EncodeAdmin(ctx.Pool, hostGroup, 7, &Admin{}, m) },
	}
	silent := map[string]func(m *core.Msg) error{
		"voter ask":    func(m *core.Msg) error { return encodeVoterAsk(ctx.Pool, hostGroup, 77, 1, m) },
		"voter answer": func(m *core.Msg) error { return encodeVoterAnswer(ctx.Pool, hostGroup, &voterAnswer{round: 1}, m) },
		"other group":  func(m *core.Msg) error { return EncodeNodeReport(ctx.Pool, hostGroup+1, &NodeReport{Node: 4}, m) },
		"txn": func(m *core.Msg) error {
			return EncodeTxn(ctx.Pool, hostGroup, 3, &Txn{Ops: []Op{Put([]byte("u/k"), make([]byte, 300))}}, m)
		},
	}
	for _, state := range []string{"asking", "fenced", "format failed"} {
		fenced := state == "fenced"
		a := NewCtlAsk(hostGroup, 1, 51, []uint32{1, 2, 3})
		if state == "format failed" {
			a.plant.lostLogRejoins = true
			a.decide()
			if ok, err := a.Done(); !ok || err != nil {
				t.Fatalf("not started: %v", err)
			}
			live := pool.Live()
			for name, enc := range silent {
				ev := core.Event{Kind: core.EvNetRecv, Peer: core.NodeID{Node: 2}}
				if err := enc(&ev.Msg); err != nil {
					t.Fatal(err)
				}
				var out CtlHostOutput
				if a.OnEvent(ctx, &ev, &out); len(out.Actions) != 0 {
					t.Errorf("format failed: a %s answered %+v", name, out.Actions)
				}
			}
			var out CtlHostOutput
			ctx.Now = 1 << 40
			if a.OnEvent(ctx, &core.Event{Kind: core.EvTimer, Timer: AskTimer}, &out); len(out.Actions) != 0 {
				t.Errorf("format failed: a timer sent %+v", out.Actions)
			}
			if ok, err := a.Done(); !ok || err != nil || pool.Live() != live {
				t.Errorf("format failed: done %v %v, %d buffers live, was %d", ok, err, pool.Live(), live)
			}
		}
		if fenced {
			ev := core.Event{Kind: core.EvNetRecv, Peer: core.NodeID{Node: 2}}
			ans := voterAnswer{logged: true, round: 1, index: 1, members: []uint32{1, 2, 3}, voterSets: voterSets{fenced: []uint32{1}}}
			if err := encodeVoterAnswer(ctx.Pool, hostGroup, &ans, &ev.Msg); err != nil {
				t.Fatal(err)
			}
			a.OnEvent(ctx, &ev, &CtlHostOutput{})
			if _, err := a.Done(); !errors.Is(err, ErrVoterFenced) {
				t.Fatalf("not fenced: %v", err)
			}
		}
		for name, enc := range sends {
			ev := core.Event{Kind: core.EvNetRecv, Peer: node}
			if err := enc(&ev.Msg); err != nil {
				t.Fatal(err)
			}
			var out CtlHostOutput
			a.OnEvent(ctx, &ev, &out)
			if len(out.Actions) != 1 || out.Actions[0].Kind != core.ActNetSend || out.Actions[0].Peer != node || !out.Actions[0].Reply {
				t.Fatalf("%s: a node's %s answered with %+v", state, name, out.Actions)
			}
			if fenced && name == "admin" {
				an, err := DecodeAdminAnswer(ctx.Pool, &out.Actions[0].Msg)
				if err != nil || !strings.Contains(an.Refused, ErrVoterFenced.Error()) {
					t.Fatalf("a fenced voter answered an admin request with %+v: %v", an, err)
				}
				free(ctx, &out.Actions[0].Msg)
				continue
			}
			at, known, _, err := DecodeLeader(ctx.Pool, &out.Actions[0].Msg)
			if err != nil || known || at != (core.NodeID{}) {
				t.Fatalf("%s: a node's %s answered leader %v known %v: %v", state, name, at, known, err)
			}
			free(ctx, &out.Actions[0].Msg)
		}
	}
}
