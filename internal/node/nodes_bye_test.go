package node

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// wbBye is node 4's clean stop: unmounted once the kernel ended the mount's connection, exited once
// its process stopped.
type wbBye struct{ unmounted, exited bool }

var (
	// openWithin bounds a program's first open after a restart, from the mount on: the requests of
	// an open and a few of their retries.
	openWithin = 5 * Interval
	// byeWithin is how long a run waits for a call whatever its faults did: past dead_wait, a
	// session lease and an election.
	byeWithin = 2 * wbQuiet
)

// byeRun is a write-back run whose node 4 stops and starts again.
type byeRun struct {
	*wbRun
	rng *core.Rand
	// all restarts every node with node 4, faulty has a fault begin around the stop, and kept kills
	// the process, which says no goodbye.
	all, faulty, kept bool
}

// call makes a program's call and waits for its return.
func (r *byeRun) call(p *sim.Process, what string, f func()) {
	r.t.Helper()
	f()
	r.drain()
	if !r.until(byeWithin, func() bool { r.drain(); return !p.Busy() }) || p.Errno != 0 {
		r.t.Fatalf("at %d %s: busy %v, errno %d", r.s.Time(), what, p.Busy(), p.Errno)
	}
}

func (r *byeRun) stay(d core.Tick) { r.until(d, func() bool { return false }) }

// fault begins one: the leader or a storage node crashed, or node 4 cut off from the leader.
func (r *byeRun) fault() {
	l := r.nodesRun.leader()
	if l < 0 {
		return
	}
	id, d := uint32(l)+firstVoter, 300_000+core.Tick(r.rng.Below(uint64(5*Interval)))
	switch r.rng.Below(3) {
	case 0:
		r.crash(id, d, r.s.Time()+d)
	case 1:
		r.crash(firstStore+1+uint32(r.rng.Below(2)), d, r.s.Time()+d)
	case 2:
		r.s.Partition(id, r.sr.id, false)
		r.cuts = append(r.cuts, cut{id, r.sr.id, r.s.Time() + d})
	}
}

// stop unmounts, has the process stop, and waits until it did.
func (r *byeRun) stop() {
	r.unmounted = true
	r.s.Node(r.sr.id).Call(core.NodeID{Node: r.sr.id}, func(ctx *core.Context, acts []core.Action) []core.Action {
		r.sr.nl.Begin(ctx)
		r.sr.nl.Quit(ctx)
		return r.sr.nodeDone(ctx, r.sr.nl.OnEvent(ctx, nil, acts))
	})
	if !r.until(QuitWait+ByeWait+Interval, func() bool { return r.exited }) {
		r.t.Fatalf("at %d the process still runs", r.s.Time())
	}
}

// restart crashes node 4, or every node, and mounts anew.
func (r *byeRun) restart() {
	n := r.s.Node(r.sr.id)
	r.mounted, r.wbBye, r.frames = false, wbBye{}, nil
	r.g = fsclient.NewMount(fsclient.Config{Volume: 1, Mount: 1, SlotLimit: 1 << 20}, 2)
	r.kern = sim.NewMount(func() core.Tick { return n.Clock().Read(r.s.Time()).Mono }, r.hist)
	const down = 300_000
	r.s.CrashFor(r.sr.id, down)
	if r.all {
		for _, sr := range r.ns[1:] {
			r.crash(sr.id, down, r.s.Time()+down)
		}
		for v := range r.vs {
			r.crash(uint32(v)+firstVoter, down, r.s.Time()+down)
		}
	}
	if !r.until(byeWithin, n.Up) {
		r.t.Fatal("node 4 is not back")
	}
	n.AddActor(core.NodeID{Node: r.sr.id}, (*wbServer)(r.wbRun))
	if !r.until(byeWithin, func() bool { return r.mounted }) {
		r.t.Fatalf("at %d not mounted again: %q", r.s.Time(), r.g.VolumeMissing())
	}
}

// run writes and closes a file, stops node 4, starts it again and reads the file: every invariant
// holds, the bytes read among them, and it gives how long the first open took from the mount on.
func (r *byeRun) run() core.Tick {
	r.t.Helper()
	if err := r.volumes(); err != nil {
		r.t.Fatal(err)
	}
	if err := r.commit("a create", 1, func(a *meta.RoundShard) bool { _, ok := attrOf(a, 1, fileIno(0)); return ok }, func(fs *meta.FS, _ *meta.RoundShard) error {
		return fs.Create(meta.RootInode, meta.RootInode, fileName(0), fileIno(0), &meta.Attr{Mode: meta.ModeFile | 0o644, Nlink: 1}, nil, 1)
	}); err != nil {
		r.t.Fatal(err)
	}
	if !r.until(setupWithin, func() bool { return r.mounted }) {
		r.t.Fatalf("not mounted: %q", r.g.VolumeMissing())
	}
	const size = 64 << 10
	p := r.kern.Process(1)
	r.call(p, "the writer's open", func() { p.Open("f0", 2) })
	r.call(p, "the write", func() { p.Write(0, wbWords(1, 0, size)) })
	r.call(p, "the writer's close", p.Close)
	r.stay(core.Tick(r.rng.Below(uint64(3 * Interval))))
	if r.faulty {
		r.fault()
		r.stay(core.Tick(r.rng.Below(uint64(Interval / 2))))
	}
	if !r.kept {
		r.stop()
	}
	r.restart()
	at := r.s.Time()
	p = r.kern.Process(2)
	r.call(p, "the first open", func() { p.Open("f0", 0) })
	took := r.s.Time() - at
	r.call(p, "the read", func() { p.Read(0, size) })
	r.call(p, "the reader's close", p.Close)
	if err := r.inv.Check(); err != nil {
		r.t.Fatal(err)
	}
	return took
}

func newByeRun(t testing.TB, seed uint64) *byeRun {
	return &byeRun{wbRun: newWbRun(t, seed), rng: core.NewRand(seed ^ 0x627965)}
}

// The first open after a clean stop, of one node or of all, waits for no session of the stopped
// process, as it does for up to dead_wait after a kill (#445).
func TestTheFirstOpenAfterACleanStopWaitsForNoSession(t *testing.T) {
	seeds.Run(t, 1, 2, func(seed uint64) {
		for _, all := range []bool{true, false} {
			var took [2]core.Tick
			for i, kept := range []bool{false, true} {
				r := newByeRun(t, seed)
				r.all, r.kept = all, kept
				took[i] = r.run()
			}
			t.Logf("seed %d, all restarted %v: first open %.2f s after the mount, %.2f s after a kill", seed, all, float64(took[0])/1e6, float64(took[1])/1e6)
			if took[0] > openWithin {
				t.Errorf("seed %d, all restarted %v: the first open took %.2f s", seed, all, float64(took[0])/1e6)
			}
		}
	})
}

// A process that stops cleanly around a fault, the leader or a storage node crashed or its link to
// the leader cut, exits in time, loses no byte a close covers, and its successor's calls return.
func TestACleanStopAroundAFaultLosesNothing(t *testing.T) {
	seeds.Run(t, 1, 4, func(seed uint64) {
		r := newByeRun(t, seed)
		r.faulty, r.all = true, r.rng.Below(2) == 0
		t.Logf("seed %d: first open %.2f s after the mount", seed, float64(r.run())/1e6)
	})
}
