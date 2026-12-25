package meta

import (
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// barredRun is a control plane with one session, whose daemon beats at each step under inc, and whose
// storage nodes report the session table's version of lag ago, but for those in behind, which hold
// the last they reported, and those in gone, which do not run.
type barredRun struct {
	*ctlRun
	c      *sessClient
	inc    uint64
	behind map[uint32]bool
	gone   map[uint32]bool
	lag    [5]core.Tick
	pushed []pushedTable
	named  uint64
}

type pushedTable struct {
	at core.Tick
	v  uint64
}

func newBarredRun(t *testing.T, p sessionPlants) *barredRun {
	r := &barredRun{ctlRun: newCtlRun(t), inc: 1, behind: map[uint32]bool{}, gone: map[uint32]bool{}}
	r.ctl.plant = p
	r.c = r.startSessions(1)[0]
	r.on(2 * SessionLease)
	return r
}

// on moves time on by d, a second at a time.
func (r *barredRun) on(d core.Tick) {
	r.t.Helper()
	for end := r.now + d; r.now < end; {
		r.step(sec)
	}
}

// step moves time on by d: then each storage node reports, the leader steps, and the daemon beats.
func (r *barredRun) step(d core.Tick) {
	r.t.Helper()
	r.tick(d)
	r.pushed = append(r.pushed, pushedTable{r.now, r.ctl.SessionTable().Version})
	for n := range uint32(5) {
		if r.gone[n] {
			continue
		}
		nr := r.reports[n]
		for i := len(r.pushed) - 1; i >= 0 && !r.behind[n]; i-- {
			if p := r.pushed[i]; p.at+r.lag[n] <= r.now {
				nr.Sessions = max(nr.Sessions, p.v)
				break
			}
		}
		r.heartbeat(&nr)
		r.beat(n, 0, false)
	}
	r.event(0, nil)
	r.sessStep()
	r.beats()
}

// change gives the control plane another leader, whose machine has the old one's plants.
func (r *barredRun) change() {
	p := r.ctl.plant
	r.failover()
	r.ctl.plant = p
	r.hearAll()
}

// beats sends the daemon's heartbeat; one a new leader does not answer yet, before its first step
// that commits nothing else, names no incarnation.
func (r *barredRun) beats() {
	r.t.Helper()
	r.c.req++
	var a SessionAnswer
	r.ctl.Renew(r.at(), true, &SessionBeat{Session: r.c.id, Incarnation: r.inc, Request: r.c.req, Sent: r.now}, &a)
	r.named = a.Incarnation
}

// evict is an owner's ask to evict the session, as for a drain it left without a word for
// recall_timeout, and reports whether the session is fenced once a lease has passed.
func (r *barredRun) evict() bool {
	r.t.Helper()
	_ = r.ctl.Evict(r.c.id, 1, r.now)
	r.on(DeadWait + sec)
	return r.fenced(r.c.id)
}

// While the control plane had no leader no session could renew, so a daemon with a lapsed lease held
// back what an owner's drain waited for. The new leader takes no ask to evict it before the daemon
// had a whole lease to answer in; one that renews and still answers nothing goes at a later ask.
func TestANewLeaderEvictsNoSessionThatCouldNotRenew(t *testing.T) {
	for _, change := range []struct {
		name string
		f    func(r *barredRun)
	}{
		{"a new leader", (*barredRun).change},
		{"its lease regained", func(r *barredRun) { r.settle(&ControlInputs{Raw: r.raw}) }},
		{"its loop stalled", func(r *barredRun) {}},
	} {
		for _, p := range []sessionPlants{{}, {evictBarred: true}} {
			r := newBarredRun(t, p)
			r.tick(3 * RecallTimeout)
			change.f(r)
			r.on(sec)
			if got := r.evict(); got != p.evictBarred {
				t.Errorf("%s, evictBarred %v: a daemon that renewed again at once was fenced: %v", change.name, p.evictBarred, got)
			}
			if !p.evictBarred && !r.evict() {
				t.Errorf("%s: a daemon silent for a whole lease under it was not evicted", change.name)
			}
		}
	}
}

// A restarted daemon answers no owner until every storage node refuses its predecessor's writes. One
// node takes the new session table late: no ask to evict the daemon counts until then, nor before it
// had a whole lease to answer in; one that still answers nothing goes at a later ask.
func TestNoSessionIsEvictedWhileItsIncarnationWaitsForAStorageNode(t *testing.T) {
	listed := 0
	for _, late := range []bool{false, true} {
		for _, p := range []sessionPlants{{}, {evictBarred: true}} {
			r := newBarredRun(t, p)
			r.behind[3], r.inc = true, 9
			r.on(RecallTimeout + sec)
			if r.named == 9 {
				t.Fatal("the incarnation was named with a storage node behind")
			}
			if late {
				r.behind[3] = false
				r.on(sec)
				if r.named != 9 {
					t.Fatal("the incarnation was not named once every storage node held it")
				}
			}
			got := r.evict()
			r.ctl.Refused(r.now, func(id uint64, by uint32, at core.Tick, waits bool) {
				if id != r.c.id || by != 1 || r.now-at != DeadWait+sec || waits == late || p.evictBarred {
					t.Errorf("acknowledged %v, evictBarred %v: the leader lists session %d's eviction asked by %d at %d as refused, its incarnation waiting %v", late, p.evictBarred, id, by, at, waits)
				}
				listed++
			})
			r.behind[3] = false
			r.on(2 * sec)
			if got = got || r.fenced(r.c.id); got != p.evictBarred {
				t.Errorf("acknowledged %v, evictBarred %v: the restarted daemon was fenced: %v", late, p.evictBarred, got)
			}
			if p.evictBarred {
				continue
			}
			if r.on(SessionLease + sec); !r.evict() {
				t.Errorf("acknowledged %v: a restarted daemon silent for a whole lease was not evicted", late)
			}
		}
	}
	if listed != 2 {
		t.Errorf("the leader listed %d refused asks, want 2", listed)
	}
}

// loops moves time on by d, half a second at a time, while the daemon restarts every period.
func (r *barredRun) loops(d, period core.Tick) {
	r.t.Helper()
	from := r.now
	for r.now < from+d {
		if r.step(sec / 2); (r.now-from)%period == 0 {
			r.inc++
		}
	}
}

func (r *barredRun) lags(d core.Tick) {
	for n := range r.lag {
		r.lag[n] = d
	}
}

// A daemon that crashes and restarts for ever is evicted within a few asks, whether the storage nodes
// hold each of its incarnations before the next or none of them.
func TestADaemonThatKeepsRestartingIsEvicted(t *testing.T) {
	stays := false
	for _, period := range []core.Tick{sec, 2 * sec, 3 * sec, 5 * sec, 10 * sec, 15 * sec, 20 * sec, 30 * sec, 45 * sec} {
		for _, lag := range []core.Tick{0, sec / 2, sec, 2 * sec, 4 * sec, 6 * sec, 12 * sec} {
			for _, p := range []sessionPlants{{}, {barEachRestart: true}} {
				r := newBarredRun(t, p)
				r.lags(lag)
				r.loops(RecallTimeout, period)
				asks := 0
				for ; !r.fenced(r.c.id) && asks < 8; asks++ {
					_ = r.ctl.Evict(r.c.id, 1, r.now)
					r.loops(RecallTimeout, period)
				}
				switch gone := r.fenced(r.c.id); {
				case p.barEachRestart:
					stays = stays || !gone
				case !gone:
					t.Errorf("a daemon that restarts every %d ms, its incarnation held after %d ms, is there after %d asks to evict it", period/1000, lag/1000, asks)
				}
			}
		}
	}
	if !stays {
		t.Error("barEachRestart: every daemon was evicted")
	}
}

// A dead daemon's locks are freed though another daemon restarts for ever sooner than the storage
// nodes take a table, once an owner asked to evict that one: each restart is a newer version of the
// table that the dead one's fence waits for too.
func TestADaemonThatKeepsRestartingHoldsUpNoOthersFence(t *testing.T) {
	for _, p := range []sessionPlants{{}, {barEachRestart: true}} {
		r := newBarredRun(t, p)
		r.ctl.StartSession(1, 99)
		dead := r.sessStep().Started[0].ID
		r.lags(2 * sec)
		r.loops(60*sec, 2*sec)
		for range 4 {
			_ = r.ctl.Evict(r.c.id, 1, r.now)
			r.loops(RecallTimeout, 2*sec)
		}
		if got := r.ctl.Holding(dead); got != p.barEachRestart {
			t.Errorf("barEachRestart %v: a session dead for 180 s holds its locks: %v", p.barEachRestart, got)
		}
	}
}

// An upgrade restarts a healthy daemon, and restarts it again while a storage node still keeps its
// first new incarnation waiting. However soon after that an owner asks, it is not evicted.
func TestADaemonRestartedTwiceByAnUpgradeIsNotEvicted(t *testing.T) {
	for after := range RecallTimeout / sec {
		r := newBarredRun(t, sessionPlants{})
		r.behind[3], r.inc = true, 9
		r.on(RecallTimeout - after*sec)
		r.inc++
		r.on(after * sec)
		if r.evict() {
			t.Errorf("a daemon restarted %d s ago, and once before, was evicted", after)
		}
	}
}

// A leader that comes while an incarnation waits gives its daemon a whole lease after the
// acknowledgement too, however short the wait it saw.
func TestANewLeaderKeepsAnIncarnationsWait(t *testing.T) {
	for _, wait := range []core.Tick{1, 3, 4, 6, 12} {
		r := newBarredRun(t, sessionPlants{})
		r.behind[3], r.inc = true, 9
		r.on(RecallTimeout)
		r.change()
		r.on(wait * sec)
		r.behind[3] = false
		for r.named != 9 {
			r.on(sec)
		}
		from := r.now
		for r.ctl.Evict(r.c.id, 1, r.now) != nil {
			r.on(sec)
		}
		if got := r.now - from; got < SessionLease {
			t.Errorf("acknowledged about %d s into the new leader's lease: evictable %d s later, want %d", wait, got/sec, SessionLease/sec)
		}
	}
}

// A storage node that died for good, with the restarted daemon's incarnation still to take, holds it
// up only until the leader marks its disks down: the incarnation is named by then, so the daemon
// answers its owners' drains, and the asks to evict it count again.
func TestADeadStorageNodeEndsTheWaitForAnIncarnation(t *testing.T) {
	r := newBarredRun(t, sessionPlants{})
	r.gone[3], r.inc = true, 9
	from := r.now
	for r.named != 9 && r.now < from+RecallTimeout {
		r.on(sec)
	}
	if took := r.now - from; r.named != 9 || took > 8*sec {
		t.Fatalf("the incarnation was named %d after %d, want 9 within 8 s of the storage node's death", r.named, took)
	}
	if r.on(SessionLease + sec); !r.evict() {
		t.Error("a daemon silent for a whole lease after it was not evicted")
	}
}

// restartRun is an owner that waits for the session's daemon, in the seed's schedule of slow storage
// nodes, stalled leaders, leader changes and restarts. The daemon answers once it served answerIn
// under an acknowledged incarnation, and restarts up to maxRestarts times. After that it restarts for
// ever and answers nothing. The owner asks to evict it after each RecallTimeout without an answer.
func restartRun(t *testing.T, seed uint64, p sessionPlants) error {
	const step, healthyFor, loopsFor = sec / 2, 240 * sec, 300 * sec
	r := newBarredRun(t, p)
	rng := rand.New(rand.NewPCG(sim.Salted(seed), 19))
	upTo := func(d core.Tick) core.Tick { return core.Tick(rng.IntN(int(d/step)+1)) * step }
	lags := func(d core.Tick) {
		for n := range r.lag {
			r.lag[n] = upTo(2 * sec)
		}
		r.lag[rng.IntN(len(r.lag))] = upTo(d)
	}
	answerIn := upTo(SessionLease - 2*sec)
	heard, served, restarts := r.now, r.now, 0
	ask := func() bool {
		if r.now-heard < RecallTimeout {
			return false
		}
		heard = r.now
		return r.ctl.Evict(r.c.id, 1, r.now) == nil
	}
	lags(40 * sec)
	for end := r.now + healthyFor; r.now < end; {
		switch rng.IntN(160) {
		case 0:
			lags(40 * sec)
		case 1, 2, 3, 4:
			if restarts < maxRestarts {
				r.inc++
				restarts++
			}
		case 5:
			pause := upTo(50 * sec)
			if r.tick(pause); pause > stallAfter {
				served = r.now
			}
		case 6:
			r.change()
		}
		if r.step(step); r.named != r.inc {
			served = r.now
		} else if r.now-served >= answerIn {
			heard = r.now
		}
		if ask() {
			return fmt.Errorf("seed %d: a daemon that restarted %d times and answers within %d s was evicted at %d", seed, restarts, answerIn/sec, r.now)
		}
	}
	lags(12 * sec)
	next, evicted := r.now, false
	for end := r.now + loopsFor; r.now < end && !evicted; {
		if r.now >= next {
			r.inc++
			next = r.now + step + upTo(40*sec)
		}
		r.step(step)
		evicted = ask()
	}
	if !evicted {
		return fmt.Errorf("seed %d: a daemon that restarted for ever for %d s was not evicted", seed, loopsFor/sec)
	}
	r.on(DeadWait + 60*sec)
	if s := r.ctl.SessionTable(); r.ctl.Holding(r.c.id) || s.Acked != s.Version {
		return fmt.Errorf("seed %d: the evicted session still holds its locks: %+v", seed, s)
	}
	return nil
}

// Whatever the control plane makes a daemon wait for, an owner's ask evicts none that answers when it
// can, however it was restarted, and does evict one that restarts for ever.
func TestOnlyADaemonThatKeepsRestartingIsEvicted(t *testing.T) {
	seeds.Run(t, 0, 20, func(seed uint64) {
		if err := restartRun(t, seed, sessionPlants{}); err != nil {
			t.Fatal(err)
		}
	})
}

func TestPlantedEvictionBugsFailTheRestartRun(t *testing.T) {
	for _, p := range []sessionPlants{{evictBarred: true}, {barEachRestart: true}} {
		caught := false
		for seed := uint64(0); seed < 60 && !caught; seed++ {
			caught = restartRun(t, seed, p) != nil
		}
		if !caught {
			t.Errorf("evictBarred %v, barEachRestart %v: no seed failed", p.evictBarred, p.barEachRestart)
		}
	}
}

// Restarts long apart are not in a row: a daemon restarted maxRestarts times before, each acknowledged
// and followed by a RecallTimeout of service, is excused for its next wait as for its first.
func TestRestartsLongApartAreEachExcused(t *testing.T) {
	r := newBarredRun(t, sessionPlants{})
	for range 2 * maxRestarts {
		r.inc++
		r.on(SessionLease + RecallTimeout + 3*sec)
	}
	r.behind[3] = true
	r.inc++
	r.on(RecallTimeout + sec)
	if r.evict() {
		t.Error("a daemon that waits for a storage node was evicted for restarts long ago")
	}
}

// A new leader's or a stall's excuse holds for a daemon past maxRestarts too, as no session could renew.
func TestALeadersExcuseHoldsWhateverTheRestarts(t *testing.T) {
	r := newBarredRun(t, sessionPlants{})
	r.behind[3] = true
	for range 2 * maxRestarts {
		r.inc++
		r.on(2 * sec)
	}
	r.behind[3] = false
	r.on(3 * sec)
	r.tick(3 * RecallTimeout)
	r.on(sec)
	if r.evict() {
		t.Error("a daemon that could not renew during a stall was evicted a second after it")
	}
}
