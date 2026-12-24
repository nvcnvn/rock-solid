package looptest

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// After a pass of 1.5 s, past member_timeout, the loop fires its timers before it reaps. A flush that finished during that
// pass must not look 1.5 s old to them: its waiting completion makes the pass count as a stop, from which an I/O's age
// counts, even when a timer fell due just before the pass ended. A flush that hangs gives no completion and keeps its age.
func TestAnIOThatFinishedDuringALongPassIsNotJudgedByItsLength(t *testing.T) {
	const long = 1_500_000
	for _, hangs := range []bool{false, true} {
		m := &recorder{arm: []core.Action{{Kind: core.ActDiskFsync, IO: 1}, timer(1, long-50_000)}}
		s := sim.New(1, sim.Settings{PoolBytes: 1 << 20})
		k := NewKernel(s, s.AddNode(sim.DefaultClock, nil, func(*sim.Node) {}).ID())
		sd := storetest.NewSimDisk(1)
		sd.D.Hang(hangs)
		dr, err := NewDisk(k, sd.D, sd.Pool())
		if err != nil {
			t.Fatal(err)
		}
		l := loop.New(loop.Config{Node: k.node, Pool: sd.Pool()}, k, m, diskDriver{dr})
		k.Attach(l)
		if err := l.AttachDisk(dr); err != nil {
			t.Fatal(err)
		}
		l.Inbox().Post(&core.Event{Kind: core.EvTimer})
		l.Pass()
		s.Advance(s.Time() + long)
		l.Pass()
		want, stood := "Timer1 kind", !hangs
		if hangs {
			want = "Timer1 "
		}
		got, ctx := m.since(1), l.Context()
		if len(got) < len(want) || got[:len(want)] != want || (ctx.Stood == ctx.Now) != stood {
			t.Fatalf("flush hangs %v: the pass after the long one handled %s, Stood %d at %d; want %s..., a stop %v", hangs, got, ctx.Stood, ctx.Now, want, stood)
		}
	}
}
