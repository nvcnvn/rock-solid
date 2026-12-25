package node

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// procMount is a mount for the process tests: ready once the test says, initialized once the
// kernel's INIT is answered, and gone once the kernel ended its connection.
type procMount struct {
	ready, initialized, gone bool
	detached                 bool
	events                   []core.Event
	quits                    int
	owing                    []uint64
}

const procTimer core.TimerID = 0x70726f63

func (m *procMount) SetGrants(*meta.GrantClient, int)     {}
func (m *procMount) SetSessions(*chunkstore.SessionTable) {}
func (m *procMount) Settled()                             {}
func (m *procMount) SetSession(_ *core.Context, _ uint64, _ core.Tick, acts []core.Action) []core.Action {
	return acts
}
func (m *procMount) Resumed(_ *core.Context, acts []core.Action) []core.Action { return acts }
func (m *procMount) Fenced() uint64                                            { return 0 }
func (m *procMount) SetTable(_ *core.Context, _ *chunkstore.Table, _ *chunkstore.Delta, acts []core.Action) []core.Action {
	return acts
}
func (m *procMount) SetMembership(_ *core.Context, _ []meta.Group, _ []meta.DiskAddr, acts []core.Action) []core.Action {
	return acts
}
func (m *procMount) SetPools([]meta.PoolGrant) {}
func (m *procMount) WantsTable() bool          { return false }
func (m *procMount) Ready() bool               { return m.ready }
func (m *procMount) Initialized() bool         { return m.initialized }
func (m *procMount) Owns(t core.TimerID) bool  { return t == procTimer }
func (m *procMount) OnEvent(_ *core.Context, ev *core.Event, acts []core.Action) ([]core.Action, error) {
	m.events = append(m.events, *ev)
	if m.gone {
		return acts, ErrMountGone
	}
	return acts, nil
}

func (m *procMount) Quit(_ *core.Context, acts []core.Action) []core.Action {
	m.quits++
	return acts
}
func (m *procMount) Detached() bool              { return m.detached }
func (m *procMount) Lives() bool                 { return m.initialized && !m.gone }
func (m *procMount) Owing(dst []uint64) []uint64 { return append(dst, m.owing...) }

func newProc(m Mount, holder bool) *Process {
	return &Process{NodeLoop: NodeLoop{Cfg: Config{Node: 1, Release: 1, Ctls: []core.NodeID{{Node: 9}}, Group: runGroup, Seed: 1}}, Mount: m, Holder: holder}
}

// A new owner's ask to re-register comes from a storage node's replica to loop 0 of the session's
// node, where the mount runs beside the node's machine, and goes to the mount, not the node.
func TestANewOwnersAskToReregisterGoesToTheMount(t *testing.T) {
	m := &procMount{}
	p := newProc(m, false)
	ctx := &core.Context{Now: 1, Pool: core.NewPool([][]byte{make([]byte, 1<<16)}, 0)}
	ev := core.Event{Kind: core.EvNetRecv, Peer: core.NodeID{Node: 3, Loop: 1}}
	if err := meta.EncodeReclaim(ctx.Pool, 5, 7, 2, &ev.Msg); err != nil {
		t.Fatal(err)
	}
	p.Begin(ctx)
	p.OnEvent(ctx, &ev, nil)
	if len(m.events) != 1 {
		t.Fatal("the node takes a new owner's ask to re-register")
	}
}

// procHolder is the descriptor holder: up from upAt, holding a mount of session, ended once the
// kernel ended the mount's connection, and the holds on their way to it.
type procHolder struct {
	upAt          core.Tick
	held          bool
	session       uint64
	ended         bool
	holdsInFlight []procHold
}

type procHold struct {
	at      core.Tick
	session uint64
	ended   *bool
}

// procRun runs process starts against one holder, each start adopting what it holds or mounting
// anew, its mount gone or its process killed at seeded times, and holds taking seeded times.
type procRun struct {
	rng    *rand.Rand
	plants procPlants
	now    core.Tick
	h      procHolder
	incs   uint64
	pool   *core.Pool
	err    error
	shapes map[string]int
	// failedAt is when the start's last hold failed, 0 for none, and open whether a hold of the
	// start landed on the holder that is up, whose restart closes the hold's connection.
	failedAt core.Tick
	open     bool
}

const (
	procLatency = 3 * HoldRetry
	procLife    = 20 * HoldRetry
)

func (r *procRun) fail(format string, args ...any) {
	if r.err == nil {
		r.err = fmt.Errorf("at %d: "+format, append([]any{r.now}, args...)...)
	}
}

// land lands every hold due by now on the holder: up, it holds the mount's session from then.
func (r *procRun) land(p *Process, live bool) {
	var left []procHold
	for _, h := range r.h.holdsInFlight {
		if h.at > r.now {
			left = append(left, h)
			continue
		}
		var err error
		if r.now < r.h.upAt {
			err = errors.New("no holder")
		} else {
			r.h.held, r.h.session, r.h.ended = true, h.session, *h.ended
		}
		if live {
			if err != nil {
				r.failedAt = r.now
			}
			r.open = r.open || err == nil
			ctx := r.ctx()
			p.HoldDone(ctx, err)
		}
	}
	r.h.holdsInFlight = left
}

// unhold fails a write of the mount's state: the driver has the holder drop the mount after the
// holds in flight land.
func (r *procRun) unhold(p *Process) {
	if !p.Unhold() {
		return
	}
	r.shapes["unheld"]++
	if !r.h.held || r.now < r.h.upAt {
		r.shapes["unheld before held"]++
	}
	for i := range r.h.holdsInFlight {
		r.h.holdsInFlight[i].at = r.now
	}
	r.land(p, true)
	if r.now >= r.h.upAt {
		r.h.held = false
	}
}

// restartHolder restarts the holder within a start: it holds nothing and is back within
// 4*HoldRetry, and the connection a landed hold left open closes.
func (r *procRun) restartHolder(p *Process) {
	r.h.held, r.h.ended = false, false
	r.h.upAt = r.now + core.Tick(r.rng.Int64N(int64(4*HoldRetry)))
	if r.open {
		r.open = false
		r.shapes["holder restarted while held"]++
		p.HolderLost(r.ctx())
	}
}

func (r *procRun) ctx() *core.Context { return &core.Context{Now: r.now, Pool: r.pool} }

// start runs one start of the process until it is killed or stops.
func (r *procRun) start() {
	m := &procMount{}
	p := newProc(m, true)
	p.plants = r.plants
	ended := false
	r.failedAt, r.open = 0, false
	session := r.rng.Uint64N(1<<32) + 1
	ctx := r.ctx()
	adopted, attached, initAt := false, false, r.now
	heldAtStart := r.h.held && r.now >= r.h.upAt && !r.h.ended
	readable := r.rng.IntN(4) != 0 && (r.shapes["unreadable"] > 0 || r.shapes["adopts"] < 4)
	if p.Taking() && heldAtStart {
		if !readable {
			p.Stop(errors.New("the state does not read"))
			r.shapes["unreadable"]++
		} else {
			inc := Incarnation(ctx)
			p.Adopt(r.h.session, inc)
			if inc <= r.incs {
				r.fail("incarnation %d is not above %d", inc, r.incs)
			}
			r.incs = inc
			if p.Cfg.Resume != r.h.session {
				r.fail("resumed session %d, not the held mount's %d", p.Cfg.Resume, r.h.session)
			}
			session, adopted, m.ready, m.initialized = r.h.session, true, true, true
			r.shapes["adopts"]++
		}
	} else {
		r.shapes["anew"]++
		if r.now < r.h.upAt {
			r.shapes["late holder"]++
		}
	}
	readyAt := r.now + core.Tick(r.rng.Int64N(int64(HoldRetry)))
	goneAt := r.now + core.Tick(r.rng.Int64N(int64(4*procLife)))
	if r.rng.IntN(3) == 0 {
		goneAt = readyAt + core.Tick(r.rng.Int64N(int64(procLatency)))
	}
	killAt := r.now + core.Tick(r.rng.Int64N(int64(2*procLife)))
	unholdAt, unheld := core.Tick(0), false
	if r.rng.IntN(4) == 0 {
		unholdAt = r.now + core.Tick(r.rng.Int64N(int64(procLife)))
	}
	restartAt := core.Tick(0)
	if r.rng.IntN(3) == 0 && (!heldAtStart || readable) {
		restartAt = r.now + core.Tick(r.rng.Int64N(int64(procLife)))
	}
	stopped := false
	for r.now < killAt && !stopped && r.err == nil {
		r.now += core.Tick(r.rng.Int64N(int64(HoldRetry/4))) + 1
		r.land(p, true)
		ctx := r.ctx()
		var ev *core.Event
		if r.now >= readyAt {
			m.ready = true
		}
		if r.now >= goneAt && !m.gone && (attached || adopted) {
			m.gone, ended = true, true
			ev = &core.Event{Kind: core.EvTimer, Timer: procTimer}
			if len(r.h.holdsInFlight) > 0 {
				r.shapes["gone with a hold in flight"]++
			}
		}
		if unholdAt != 0 && r.now >= unholdAt && !unheld && !ended && (attached || adopted) {
			unheld = true
			r.unhold(p)
		}
		if restartAt != 0 && r.now >= restartAt {
			r.restartHolder(p)
			restartAt = 0
		}
		p.Begin(ctx)
		p.OnEvent(ctx, ev, nil)
		for i := 0; i < len(p.Steps); i++ {
			switch p.Steps[i] {
			case StepAttach:
				if adopted || attached {
					r.fail("mounted again")
				}
				attached, m.initialized, initAt = true, true, r.now
			case StepHold:
				if !m.initialized || ended {
					r.fail("held a mount before its INIT or after its end")
				}
				if unheld {
					r.fail("held a mount again after a write of its state failed")
				}
				if r.failedAt != 0 && r.now < r.failedAt+HoldRetry {
					r.fail("held again %d after a failed hold, before HoldRetry", r.now-r.failedAt)
				}
				r.h.holdsInFlight = append(r.h.holdsInFlight, procHold{at: r.now + core.Tick(r.rng.Int64N(int64(procLatency))), session: session, ended: &ended})
			case StepRelease:
				if !ended {
					r.fail("released a live mount")
				}
				if r.now >= r.h.upAt {
					r.h.held = false
				}
			case StepStop:
				stopped = true
			}
		}
		p.Steps = p.Steps[:0]
		if heldAtStart && !readable {
			if attached || !r.h.held {
				r.fail("a state that does not read was not left to the holder")
			}
			r.h.held = false // an operator has the holder drop it
			return
		}
		if !ended && !unheld && m.initialized && r.now >= max(r.h.upAt, initAt)+2*HoldRetry+procLatency && len(r.h.holdsInFlight) == 0 && (!r.h.held || r.h.session != session) {
			r.fail("a live mount is not held %d past its holder's start", r.now-r.h.upAt)
		}
		if ended && len(r.h.holdsInFlight) == 0 && r.h.held && r.h.session == session && r.now >= r.h.upAt {
			r.fail("the holder holds the ended mount of session %d", session)
		}
	}
	if !stopped {
		r.shapes["killed"]++
	}
	// Holds in flight at a kill land or not; the next start finds what landed.
	r.now += procLatency
	r.land(p, false)
	r.h.ended = r.h.ended || r.h.held && r.h.session == session && ended
	if r.rng.IntN(4) == 0 {
		r.h.upAt, r.h.held = r.now+core.Tick(r.rng.Int64N(int64(4*HoldRetry))), false
	}
}

func runProc(seed uint64, plants procPlants) (map[string]int, error) {
	r := &procRun{rng: rand.New(rand.NewPCG(sim.Salted(seed), seed^0x9e3779b97f4a7c15)), plants: plants, now: 1, pool: core.NewPool([][]byte{make([]byte, 1<<16)}, 0), shapes: map[string]int{}}
	r.h.upAt = core.Tick(r.rng.Int64N(int64(4 * HoldRetry)))
	for i := 0; r.err == nil && (i < 80 || i < 800 && slices.ContainsFunc(procShapes, func(s string) bool { return r.shapes[s] == 0 })); i++ {
		r.start()
	}
	return r.shapes, r.err
}

// procShapes are the starts every seed's run takes, starting past 80 until it took each.
var procShapes = []string{"adopts", "anew", "unreadable", "late holder", "killed", "gone with a hold in flight", "unheld", "holder restarted while held"}

// A restart adopts the mount its holder holds, resuming its session under an incarnation above
// every earlier one, mounts anew when nothing is held, and leaves a held mount whose state does
// not read to the holder; a holder that starts late, or restarts while the process lives, gets the
// mount within HoldRetry and a hold's latency of its start, and a mount that ended is released
// only after the hold in flight lands.
func TestARestartedProcessAdoptsOrMountsAnew(t *testing.T) {
	seeds.Run(t, 1, 50, func(seed uint64) {
		shapes, err := runProc(seed, procPlants{})
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		for _, s := range procShapes {
			if shapes[s] == 0 {
				t.Fatalf("seed %d: no start %s: %v", seed, s, shapes)
			}
		}
	})
	t.Run("ReleaseAheadOfTheHold", func(t *testing.T) {
		for seed := uint64(1); seed <= 50; seed++ {
			if shapes, err := runProc(seed, procPlants{releaseFirst: true}); err != nil {
				if !strings.Contains(err.Error(), "holds the ended mount") {
					t.Fatalf("seed %d: %v", seed, err)
				}
				t.Logf("seed %d: %v (%v)", seed, err, shapes)
				return
			}
		}
		t.Fatal("a release ahead of the hold in flight fails no seed")
	})
	t.Run("RestartedHolderIgnored", func(t *testing.T) {
		for seed := uint64(1); seed <= 50; seed++ {
			if shapes, err := runProc(seed, procPlants{keepHeld: true}); err != nil {
				if !strings.Contains(err.Error(), "is not held") {
					t.Fatalf("seed %d: %v", seed, err)
				}
				t.Logf("seed %d: %v (%v)", seed, err, shapes)
				return
			}
		}
		t.Fatal("a restarted holder's close ignored fails no seed")
	})
}
