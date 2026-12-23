package sim_test

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

type passSeen struct {
	kind  core.EventKind
	timer core.TimerID
	io    core.IOID
	at    core.Tick
	stood bool
}

// passRun runs one loop: its first event asks for acts, and a pass of busy begins at once.
func passRun(set sim.DiskSettings, acts []core.Action, busy, until core.Tick, hang bool) []passSeen {
	s := sim.New(1, sim.Settings{PoolBytes: 1 << 20})
	var got []passSeen
	var n *sim.Node
	n = s.AddNode(sim.DefaultClock, []sim.DiskSpec{{Blocks: 256, Settings: set}}, func(*sim.Node) {})
	n.Disk(0).Hang(hang)
	s.Advance(10)
	start := s.Time()
	base := n.Context().Now
	id := n.Start(sim.MachineFunc(func(ctx *core.Context, ev *core.Event, out []core.Action) []core.Action {
		got = append(got, passSeen{kind: ev.Kind, timer: ev.Timer, io: ev.IO, at: s.Time() - start, stood: ctx.Stood != 0})
		return out
	}), n.Disk(0))
	n.Call(id, func(_ *core.Context, out []core.Action) []core.Action {
		for i := range acts {
			if acts[i].Kind == core.ActSetTimer {
				acts[i].At += base
			}
		}
		return append(out, acts...)
	})
	n.Call(id, func(_ *core.Context, out []core.Action) []core.Action { n.Spend(0, busy); return out })
	for s.Next() != 0 && s.Time()-start < until {
		s.Step()
	}
	return got
}

// A flush of 5 ms issued as a pass of 1 ms begins finishes at 5 ms, and the loop takes it no sooner.
func TestReviewAnIOLongerThanThePassFinishesAtItsOwnTime(t *testing.T) {
	set := sim.DiskSettings{Latency: sim.DiskLatency{Read: 80, Write: 20, Flush: 5000, Trim: 20}}
	got := passRun(set, []core.Action{{Kind: core.ActDiskFsync, IO: 1}}, 1000, 1_000_000, false)
	if len(got) != 1 || got[0].at != 5000 {
		t.Fatalf("a flush of 5000 beside a pass of 1000 finished as %+v, want at 5000", got)
	}
}

// loop.Loop counts a long pass as a stop from the first deadline it missed, unless other work waited: a timer due 50 ms before a
// pass of 1.5 s ends is no stop (looptest's TestAnIOThatFinishedDuringALongPassIsNotJudgedByItsLength, hangs true), so a flush
// that hangs keeps its age.
func TestReviewAHungFlushKeepsItsAgeOverALongPass(t *testing.T) {
	acts := []core.Action{{Kind: core.ActDiskFsync, IO: 1}, {Kind: core.ActSetTimer, Timer: 1, At: 1_450_000}}
	got := passRun(sim.DefaultDiskSettings(), acts, 1_500_000, 3_000_000, true)
	if len(got) != 1 || got[0].timer != 1 || got[0].stood {
		t.Fatalf("the timer due 50 ms before the pass's end was handled as %+v, want with no stop", got)
	}
}

// What a pass does leaves at its end, and what falls due meanwhile is taken then, on a node that crashes in it not at all.
func TestReviewAPassHoldsWhatItAsksUntilItEnds(t *testing.T) {
	got := passRun(sim.DefaultDiskSettings(), []core.Action{{Kind: core.ActSetTimer, Timer: 1, At: 100_000}}, 300_000, 1_000_000, false)
	if len(got) != 1 || got[0].at != 300_000 || !got[0].stood {
		t.Fatalf("a timer due at 100 ms in a pass of 300 ms was handled as %+v", got)
	}
}

// What a pass of 5 ms asks for leaves at its end, so its flush of 1 ms is done at 6 ms; one asked for before is done in it and taken at
// its end.
func TestReviewWhatAPassAsksLeavesAtItsEnd(t *testing.T) {
	s := sim.New(1, sim.Settings{PoolBytes: 1 << 20})
	n := s.AddNode(sim.DefaultClock, []sim.DiskSpec{{Blocks: 256, Settings: sim.DefaultDiskSettings()}}, func(*sim.Node) {})
	s.Advance(10)
	got := map[core.IOID]core.Tick{}
	id := n.Start(sim.MachineFunc(func(_ *core.Context, ev *core.Event, out []core.Action) []core.Action {
		got[ev.IO] = s.Time() - 10
		return out
	}), n.Disk(0))
	n.Call(id, func(_ *core.Context, out []core.Action) []core.Action {
		return append(out, core.Action{Kind: core.ActDiskFsync, IO: 1})
	})
	n.Call(id, func(_ *core.Context, out []core.Action) []core.Action {
		n.Spend(0, 5000)
		return append(out, core.Action{Kind: core.ActDiskFsync, IO: 2})
	})
	for s.Next() != 0 {
		s.Step()
	}
	if got[1] != 5000 || got[2] != 6000 {
		t.Fatalf("flushes done at %v, want 1 at 5000 and 2 at 6000", got)
	}
}
