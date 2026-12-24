package node

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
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

// One process holds a file's lock as its daemon dies for longer than the lease. Under the mount's next session every
// change of the other processes fails EIO, though each starts after the session did, until the holder closes the file; then they
// are served again. The swarm run's rule excuses the first and not a mount that refuses for good.
func TestTheSwarmRunExcusesAChangeWhileALockOfALeftSessionIsHeld(t *testing.T) {
	for name, kept := range map[string]bool{"let go at the close": false, "planted, never let go": true} {
		t.Run(name, func(t *testing.T) {
			w := handOnRun(t, swarmDraw{})
			m := w.mounts[1]
			if kept {
				plant := w.planted
				w.planted = func() { plant(); m.g.PlantLeftLocksKept() }
			}
			holder, other := m.procs[0], m.procs[1]
			for _, p := range m.procs {
				p.job = jobNames
			}
			do := func(p *swarmProc, call func(p *sim.Process)) sim.Op {
				t.Helper()
				call(p.p)
				m.drain()
				if !w.until(callsWithin, func() bool { return !p.p.Busy() }) {
					t.Fatal("a call never returned")
				}
				return w.lastOp()
			}
			create := func(name string) sim.Op {
				t.Helper()
				return do(other, func(p *sim.Process) { p.Create(name, flagsCreate) })
			}
			do(holder, func(p *sim.Process) { p.Create("locked", flagsCreate) })
			if op := do(holder, func(p *sim.Process) { p.Lock(true) }); op.Output[0] != 0 {
				t.Fatalf("the lock fails with errno %d", op.Output[0])
			}
			first := m.session
			w.down(m.node, 15_000_000)
			if !w.until(callsWithin, func() bool { return m.session != first && m.leaseEnd != 0 }) {
				t.Fatal("the mount took no new session")
			}
			w.until(1_000_000, func() bool { return false })

			refused := create("while")
			if refused.Output[0] != uint64(fsclient.EIO) {
				t.Fatalf("a create beside a lock of the session before answers errno %d, want EIO", refused.Output[0])
			}
			if !other.took(len(w.hist.Ops()) - 1) {
				t.Fatalf("the run fails a create the mount is to refuse: %v", w.err)
			}
			read, there := refused, refused
			read.Input[0] = sim.FileRead
			if m.refuses(read) || w.mounts[0].refuses(there) {
				t.Fatal("the run excuses a read too, or a change through the other mount")
			}

			do(holder, (*sim.Process).Close)
			w.until(1_000_000, func() bool { return false })
			after := create("after")
			if passed := other.took(len(w.hist.Ops()) - 1); passed == kept || (after.Output[0] != 0) != kept {
				t.Fatalf("a create once the holder closed the file answers errno %d, and the run takes it: %v", after.Output[0], passed)
			}
		})
	}
}
