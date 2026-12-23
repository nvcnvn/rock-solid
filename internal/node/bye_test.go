package node

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// byeStop is what a stopping process did: the first and last goodbye it sent, 0 for none, when it
// stopped, and the mount's events and the renewals sent after the first goodbye.
type byeStop struct {
	first, last, stopped core.Tick
	after                int
}

const byeSession = 7

// stopAt asks a process with a session to stop at tick 1 and makes a pass each 50 ms: set changes
// the mount before each, the leader answers goodbyes fenced from fencedAt on, held before, and a
// peer's message comes for the mount on every pass.
func stopAt(t *testing.T, m *procMount, p *Process, set func(now core.Tick), fencedAt core.Tick) (s byeStop) {
	t.Helper()
	ctx := &core.Context{Now: 1, Pool: core.NewPool([][]byte{make([]byte, 1<<20)}, 0)}
	p.Cfg.Session = true
	p.Begin(ctx)
	req, _ := p.N.sess.Starting()
	p.N.sess.Started(req, byeSession)
	p.Quit(ctx)
	var timers []core.Tick
	events := 0
	pass := func(ctx *core.Context, ev *core.Event) {
		p.Begin(ctx)
		for _, a := range p.OnEvent(ctx, ev, nil) {
			if a.Kind == core.ActSetTimer && a.Timer == QuitTimer {
				timers = append(timers, a.At)
			}
		}
	}
	for now := core.Tick(1); s.stopped == 0 && now < 3*QuitWait; now += 50_000 {
		ctx.Now, ctx.Raw = now, now
		set(now)
		var evs []*core.Event
		ask := core.Event{Kind: core.EvNetRecv, Peer: core.NodeID{Node: 3, Loop: 1}}
		if err := meta.EncodeReclaim(ctx.Pool, 5, byeSession, 2, &ask.Msg); err != nil {
			t.Fatal(err)
		}
		evs = append(evs, nil, &ask, &core.Event{Kind: core.EvTimer, Timer: SessionTimer})
		if len(timers) > 0 && now >= timers[len(timers)-1] {
			evs, timers = append(evs, &core.Event{Kind: core.EvTimer, Timer: QuitTimer}), nil
		}
		for i := 0; i < len(evs) && s.stopped == 0; i++ {
			pass(ctx, evs[i])
			if s.first == 0 {
				events = len(m.events)
			}
			for _, a := range p.Out.Actions {
				var b meta.SessionBeat
				if a.Kind != core.ActNetSend || meta.DecodeSessionBeat(ctx.Pool, &a.Msg, &b) != nil {
					continue
				}
				if !b.Leaving {
					if s.first != 0 {
						s.after++
					}
					continue
				}
				if s.last = now; s.first == 0 {
					s.first = now
				}
				ans := meta.SessionAnswer{Request: b.Request, Incarnation: b.Incarnation, Raw: now, Status: meta.SessionHeld}
				if now >= fencedAt {
					ans.Status = meta.SessionFenced
				}
				ev := &core.Event{Kind: core.EvNetRecv, Peer: p.N.Ctl()}
				if err := meta.EncodeRenewed(ctx.Pool, runGroup, 1, &ans, &ev.Msg); err != nil {
					t.Fatal(err)
				}
				evs = append(evs, ev)
			}
			if slices.Contains(p.Steps, StepStop) {
				s.stopped = now
			}
		}
	}
	s.after += len(m.events) - events
	return s
}

// A process that stops says goodbye for its session only when no successor can take its mount: the
// kernel ended the connection, or no holder ever had it. It says so once its mount is owed no commit
// and, for a mount the kernel still serves, CacheTrust later; it stops once the leader fenced the
// session, or ByeWait after its first goodbye with no answer. A mount left with the holder keeps
// its session, as does a stop that gave its commits up.
func TestAStoppingProcessSaysGoodbyeOnlyForAMountNobodyTakes(t *testing.T) {
	const at, never, handed = core.Tick(1), core.Tick(1) << 60, true
	second := core.Tick(1_000_001)
	for _, c := range []struct {
		name            string
		mounted, handed bool
		detached        bool
		owing           bool
		clearAt         core.Tick
		fencedAt        core.Tick
		first, stopped  core.Tick
	}{
		{"unmounted a second later", true, handed, true, false, second, at, second, second},
		{"unmounted, its last commit a second later", false, handed, false, true, second, at, second, second},
		{"unmounted, no leader answers", true, handed, true, false, second, never, second, second + ByeWait},
		{"never mounted", false, false, false, false, never, at, at, at},
		{"mounted, no holder", true, false, false, false, never, at, at + CacheTrust, at + CacheTrust},
		{"mounted, no holder, no leader answers", true, false, false, false, never, never, at + CacheTrust, at + CacheTrust + ByeWait},
		{"mounted, held for a successor", true, handed, false, false, never, at, 0, at},
		{"off its path with a file still open", true, handed, true, false, never, at, 0, at + QuitWait},
		{"off its path with a file still open, no holder", true, false, true, false, never, at, 0, at + QuitWait},
		{"commits given up", false, handed, false, true, never, at, 0, at + QuitWait},
	} {
		m := &procMount{ready: true, initialized: c.mounted, detached: c.detached}
		if c.owing {
			m.owing = []uint64{9}
		}
		p := newProc(m, false)
		p.handed = c.handed
		s := stopAt(t, m, p, func(now core.Tick) {
			if now >= c.clearAt {
				m.owing, m.detached, m.gone = nil, false, true
			}
		}, c.fencedAt)
		if s.first != c.first || s.stopped != c.stopped || s.after != 0 {
			t.Errorf("%s: said goodbye at %d, want %d; stopped at %d, want %d; %d events or renewals after the goodbye", c.name, s.first, c.first, s.stopped, c.stopped, s.after)
		}
	}
}

// An adopted mount, or one a hold in flight may leave with the holder, is a successor's to take:
// with byeHandedOver (neg-bye-handoff) its process says goodbye and cuts its programs off.
func TestAMountASuccessorMayTakeKeepsItsSession(t *testing.T) {
	for _, plant := range []bool{false, true} {
		for name, hand := range map[string]func(p *Process){
			"adopted": func(p *Process) { p.Adopt(byeSession, 2) },
			"held":    func(p *Process) { p.mounted = true; p.hold(&core.Context{Now: 1}) },
		} {
			m := &procMount{ready: true, initialized: true}
			p := newProc(m, true)
			p.plants.byeHandedOver = plant
			hand(p)
			if s := stopAt(t, m, p, func(core.Tick) {}, 1); (s.first != 0) != plant {
				t.Errorf("%s, planted %v: said goodbye at %d", name, plant, s.first)
			}
		}
	}
}

// attachedMount is a mount attached to the kernel, whose INIT the process answers as it stops with atQuit set.
type attachedMount struct {
	*procMount
	atQuit bool
}

func (m *attachedMount) Lives() bool { return !m.gone }
func (m *attachedMount) Quit(ctx *core.Context, acts []core.Action) []core.Action {
	m.initialized = m.initialized || m.atQuit
	return m.procMount.Quit(ctx, acts)
}

// A mount whose INIT is answered as its process stops, or while the process waits for the kernel's
// attribute timeouts, ends with the process: it is never sent to the holder and its session ended too.
func TestAStoppingProcessNeverBothHoldsAMountAndEndsItsSession(t *testing.T) {
	for _, atQuit := range []bool{true, false} {
		m := &attachedMount{procMount: &procMount{ready: true}, atQuit: atQuit}
		p := newProc(m, true)
		p.mounted = true
		s := stopAt(t, m.procMount, p, func(now core.Tick) { m.initialized = m.initialized || now > CacheTrust/2 && !atQuit }, 1)
		if held := slices.Contains(p.Steps, StepHold); held || s.first == 0 {
			t.Errorf("INIT answered at the stop %v: sent to the holder %v, goodbye at %d", atQuit, held, s.first)
		}
	}
}

// An adopted mount whose device failed the daemon before its first hold is still the holder's.
func TestAnAdoptedMountThatFailedAtOnceKeepsItsSession(t *testing.T) {
	m := &procMount{ready: true, initialized: true}
	p := newProc(m, true)
	p.Adopt(byeSession, 2)
	p.end(false)
	if s := stopAt(t, m, p, func(core.Tick) {}, 1); s.first != 0 {
		t.Errorf("said goodbye at %d for a mount the holder has", s.first)
	}
}

// A stop whose last commit ends just before QuitWait, of a mount the kernel still serves, still ends
// ByeWait after it, under the 10 s after which the CSI mounter kills it.
func TestASlowStopStaysUnderTheKill(t *testing.T) {
	m := &procMount{ready: true, initialized: true, owing: []uint64{9}}
	s := stopAt(t, m, newProc(m, false), func(now core.Tick) {
		if now >= QuitWait-100_000 {
			m.owing = nil
		}
	}, 1<<60)
	if s.stopped > QuitWait+ByeWait+50_000 {
		t.Errorf("stopped at %.2f s", float64(s.stopped)/1e6)
	}
}

// After its goodbye a process hands its mount nothing, so that nothing the mount holds, a request
// sent again or one an answer frees, goes under the session: serving it on (byeThenServe) would.
func TestAProcessHandsItsMountNothingAfterItsGoodbye(t *testing.T) {
	for _, plant := range []bool{false, true} {
		m := &procMount{ready: true, gone: true}
		p := newProc(m, false)
		p.plants.byeThenServe = plant
		if s := stopAt(t, m, p, func(core.Tick) {}, 1<<60); s.first == 0 || (s.after != 0) != plant {
			t.Errorf("planted %v: goodbye at %d, then %d events of the mount or renewals", plant, s.first, s.after)
		}
	}
}
