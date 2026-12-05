package node

import (
	"errors"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A process learns the format level from each membership answer and runs on at its release's
// level, but stops, handing its devices no membership, at an answer above its release; a node
// planted with the format model's keepRunning runs on.
func TestAProcessStopsOnALevelAboveItsRelease(t *testing.T) {
	for _, keepRunning := range []bool{false, true} {
		p := &Process{NodeLoop: NodeLoop{Cfg: Config{Node: 4, Release: 2, Ctls: []core.NodeID{ctl}, Group: group}}}
		ctx := core.Context{Now: 1, Pool: sim.NewPool(1<<20, 0)}
		answer := func(level uint32) {
			ev := core.Event{Kind: core.EvNetRecv, Peer: ctl}
			if err := meta.EncodeDisks(ctx.Pool, group, &meta.Membership{Format: level}, &ev.Msg); err != nil {
				t.Fatal(err)
			}
			p.Begin(&ctx)
			p.N.plant.keepRunning = keepRunning
			p.OnEvent(&ctx, &ev, nil)
		}
		answer(2)
		if p.Err != nil || !p.Out.Member || p.N.format != 2 {
			t.Fatalf("at its own level: err %v, member %v, level %d", p.Err, p.Out.Member, p.N.format)
		}
		answer(1)
		answer(3)
		stopped := errors.Is(p.Err, meta.ErrOldRelease) && slices.Contains(p.Steps, StepStop) && !p.Out.Member
		if stopped == keepRunning || p.N.format != 3 {
			t.Fatalf("keepRunning %v: at a level above its release: err %v, steps %v, member %v, level %d", keepRunning, p.Err, p.Steps, p.Out.Member, p.N.format)
		}
	}
}
