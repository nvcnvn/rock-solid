package meta

import (
	"errors"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// TestAnAskingOrFencedVoterTellsANodeItKnowsNoLeader: a voter with no log, asking or fenced,
// answers each message a storage node or the admin command sends a voter, on the connection it came
// in on, that it knows no leader, so the sender moves to its next voter rather than waiting (#240);
// fenced, it refuses an admin request naming the fence, as it never starts.
func TestAnAskingOrFencedVoterTellsANodeItKnowsNoLeader(t *testing.T) {
	ctx := &core.Context{Pool: sim.NewPool(1<<20, 0)}
	node := core.NodeID{Node: 4, Loop: 1}
	sends := map[string]func(m *core.Msg) error{
		"report":        func(m *core.Msg) error { return EncodeNodeReport(ctx.Pool, hostGroup, &NodeReport{Node: 4}, m) },
		"session fetch": func(m *core.Msg) error { return EncodeSessionFetch(ctx.Pool, hostGroup, 7, m) },
		"table fetch":   func(m *core.Msg) error { return EncodeTableFetch(ctx.Pool, hostGroup, m) },
		"session start": func(m *core.Msg) error { return EncodeSessionStart(ctx.Pool, hostGroup, 7, m) },
		"session beat":  func(m *core.Msg) error { return EncodeSessionBeat(ctx.Pool, hostGroup, &SessionBeat{Session: 1}, m) },
		"admin":         func(m *core.Msg) error { return EncodeAdmin(ctx.Pool, hostGroup, 7, &Admin{}, m) },
	}
	for _, fenced := range []bool{false, true} {
		a := NewCtlAsk(hostGroup, 1, 51, []uint32{1, 2, 3})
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
				t.Fatalf("fenced %v: a node's %s answered with %+v", fenced, name, out.Actions)
			}
			if fenced && name == "admin" {
				an, err := DecodeAdminAnswer(ctx.Pool, &out.Actions[0].Msg)
				if err != nil || !strings.Contains(an.Refused, ErrVoterFenced.Error()) {
					t.Fatalf("a fenced voter answered an admin request with %+v: %v", an, err)
				}
				free(ctx, &out.Actions[0].Msg)
				continue
			}
			at, known, err := DecodeLeader(ctx.Pool, &out.Actions[0].Msg)
			if err != nil || known || at != (core.NodeID{}) {
				t.Fatalf("fenced %v: a node's %s answered leader %v known %v: %v", fenced, name, at, known, err)
			}
			free(ctx, &out.Actions[0].Msg)
		}
	}
}
