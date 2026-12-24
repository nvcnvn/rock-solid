package node

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// handOnRun is a swarm run with no fault and no job begun, its mounts held by their holders and the shared files made.
func handOnRun(t *testing.T, d swarmDraw) *swarmRun {
	d.disk.replicas = 2
	w := newSwarmRun(t, 1, d, nil)
	if err := w.volumes(); err != nil {
		t.Fatal(err)
	}
	if !w.until(setupWithin, func() bool { return w.mounts[0].held && w.mounts[1].held }) {
		t.Fatal("a mount is not ready")
	}
	if err := w.makeFiles(); err != nil {
		t.Fatal(err)
	}
	return w
}

// killOnce kills mount m's daemon for away once done holds, with p's call still unanswered.
func (w *swarmRun) killOnce(t *testing.T, m *swarmMount, p *sim.Process, away core.Tick, done func() bool) {
	t.Helper()
	if !w.until(callsWithin, func() bool { return done() || !p.Busy() }) || !p.Busy() {
		t.Fatalf("at %d the call returned, or never came so far, before the kill: errno %d", w.s.Time(), p.Errno)
	}
	if !w.down(m.node, away) {
		t.Fatal("the daemon is down already")
	}
}

// named reports whether the filesystem group's leader has name in the root, or as gone says has it not.
func (w *swarmRun) named(name string, gone bool) bool {
	_, a := w.leader()
	if a == nil {
		return false
	}
	_, ok := get(a, fsKey(1, meta.Key{Inode: meta.RootInode, Tag: meta.InodeEntry, Name: []byte(name)}))
	return ok != gone
}

// A call on a name is done and its daemon killed before the answer. The next daemon comes back past the
// lease, takes a new session, and is killed with the call sent again, for short or past its lease too.
// The third daemon answers the call as its first send did.
func TestTheSwarmsDaemonsAnswerACallDoneTwoDaemonsAgoAsItWasDone(t *testing.T) {
	const pastLease = 15_000_000
	for _, c := range []struct {
		name string
		call func(p *sim.Process)
		done func(w *swarmRun) bool
	}{
		{"create", func(p *sim.Process) { p.Create("new", flagsCreate) }, func(w *swarmRun) bool { return w.named("new", false) }},
		{"unlink", func(p *sim.Process) { p.Unlink("old") }, func(w *swarmRun) bool { return w.named("old", true) }},
		{"rename", func(p *sim.Process) { p.Rename("old", "new") }, func(w *swarmRun) bool { return w.named("old", true) }},
	} {
		for again, away := range map[string]core.Tick{"in its lease": 1_000_000, "past its lease": pastLease} {
			t.Run(c.name+", the second away "+again, func(t *testing.T) {
				w := handOnRun(t, swarmDraw{})
				m := w.mounts[1]
				p := m.procs[0]
				for _, call := range []func(p *sim.Process){func(p *sim.Process) { p.Create("old", flagsCreate) }, (*sim.Process).Close} {
					if err := w.do(p, setupWithin, "setup", call); err != nil {
						t.Fatal(err)
					}
				}
				first := m.session
				c.call(p.p)
				m.drain()
				w.killOnce(t, m, p.p, pastLease, func() bool { return c.done(w) })
				w.killOnce(t, m, p.p, away, func() bool { return m.session != first && m.leaseEnd != 0 })
				if !w.until(callsWithin, func() bool { return !p.p.Busy() }) {
					t.Fatal("the call never returned")
				}
				if p.p.Errno != 0 {
					t.Fatalf("the call was done once and answers errno %d", p.p.Errno)
				}
			})
		}
	}
}
