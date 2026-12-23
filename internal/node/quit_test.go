package node

import (
	"errors"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A process asked to stop does so once its mount is owed no commit: in the same pass with nothing
// owed, once a detached mount's connection ended, and after QuitWait, less than the CSI mounter's 10 s, naming the files it gave up on.
func TestAStoppingProcessWaitsForItsMountsCommits(t *testing.T) {
	for _, c := range []struct {
		name          string
		detached      bool
		owing, gaveUp []uint64
		end, stops    core.Tick
	}{
		{"nothing owed", false, nil, nil, 0, 1},
		{"owed for a second", false, []uint64{7}, nil, 1_000_001, 1_000_001},
		{"stuck", false, []uint64{7, 9}, []uint64{7, 9}, 1 << 60, 1 + QuitWait},
		{"detached for a second, nothing owed yet", true, nil, nil, 1_000_001, 1_000_001},
		{"detached with a file still open", true, nil, nil, 1 << 60, 1 + QuitWait},
	} {
		m := &procMount{ready: true, initialized: true, detached: c.detached, owing: c.owing}
		p := newProc(m, false)
		p.mounted = true
		pool := core.NewPool([][]byte{make([]byte, 1<<16)}, 0)
		stopped, armed := core.Tick(0), core.Tick(0)
		for _, now := range []core.Tick{1, 2, 1_000_000, 1_000_001, QuitWait, 1 + QuitWait, 2 + QuitWait} {
			ctx := &core.Context{Now: now, Pool: pool}
			if now >= c.end {
				m.owing, m.detached = nil, false
			}
			p.Begin(ctx)
			p.Quit(ctx)
			var ev *core.Event
			if armed != 0 && now >= armed {
				ev, armed = &core.Event{Kind: core.EvTimer, Timer: QuitTimer}, 0
			}
			for _, a := range p.OnEvent(ctx, ev, nil) {
				if a.Kind == core.ActSetTimer && a.Timer == QuitTimer {
					armed = a.At
				}
			}
			if i := slices.Index(p.Steps, StepStop); i >= 0 && stopped == 0 {
				stopped = now
				if !slices.Equal(p.GaveUp, c.gaveUp) {
					t.Errorf("%s: gave up on %v, want %v", c.name, p.GaveUp, c.gaveUp)
				}
			} else if i >= 0 {
				t.Errorf("%s: stopped again at %d", c.name, now)
			}
			p.Steps = p.Steps[:0]
		}
		if stopped != c.stops || m.quits != 1 || p.Err != nil {
			t.Errorf("%s: stopped at %d, want %d, %d quits, error %v", c.name, stopped, c.stops, m.quits, p.Err)
		}
	}
}

// A process that fails while it waits stops for that, once.
func TestAProcessThatFailsWhileStoppingStopsOnce(t *testing.T) {
	m := &procMount{ready: true, owing: []uint64{7}}
	p := newProc(m, false)
	ctx := &core.Context{Now: 1, Pool: core.NewPool([][]byte{make([]byte, 1<<16)}, 0)}
	p.Begin(ctx)
	p.Quit(ctx)
	p.OnEvent(ctx, nil, nil)
	why := errors.New("failed")
	p.Stop(why)
	p.OnEvent(&core.Context{Now: 1 + QuitWait, Pool: ctx.Pool}, nil, nil)
	if !slices.Equal(p.Steps, []Step{StepStop}) || p.Err != why {
		t.Errorf("steps %v, error %v", p.Steps, p.Err)
	}
}
