package looptest

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/clock"
)

// A loop's context carries the host's sleep since boot (CLOCK_BOOTTIME less CLOCK_MONOTONIC) and
// the VMClock marker as its pass read them: a suspend moves Slept by its length, a restore the marker.
func TestTheLoopsContextCarriesSleptAndMarker(t *testing.T) {
	s := sim.New(1, sim.Settings{PoolBytes: 1 << 20})
	node := s.AddNode(sim.DefaultClock, nil, func(*sim.Node) {})
	k := NewKernel(s, node.ID())
	a := &arms{Kernel: k}
	m := &ticking{rand: node.Fork()}
	l := loop.New(loop.Config{Node: node.ID(), Pool: sim.NewPool(1<<20, 0)}, a, m, &Wire{})
	k.Attach(l)
	node.AddActor(node.Start(&counter{}, nil), &Actor{K: k, L: l})
	pass := func() {
		for p := l.Passes(); l.Passes() < p+1; {
			l.Inbox().Post(&core.Event{Kind: core.EvNetRecv})
			if !s.Step() {
				t.Fatal("the run stopped")
			}
		}
	}
	pass()
	c0 := node.Clock().Read(s.Time())
	if got := l.Context(); got.Slept != c0.Boot-c0.Mono || got.Marker != c0.Marker {
		t.Fatalf("the context carries slept %d marker %d, the clocks %d and %d", got.Slept, got.Marker, c0.Boot-c0.Mono, c0.Marker)
	}
	s.Pause(node.ID(), clock.Suspend, 3*second, false)
	pass()
	pass()
	if got := l.Context(); got.Slept-(c0.Boot-c0.Mono) != 3*second {
		t.Fatalf("after a 3 s suspend the context's slept moved %d", got.Slept-(c0.Boot-c0.Mono))
	}
	s.Pause(node.ID(), clock.Restore, second, false)
	pass()
	pass()
	if got := l.Context(); got.Marker != c0.Marker+1 {
		t.Fatalf("after a restore the context's marker is %d, not %d", got.Marker, c0.Marker+1)
	}
}
