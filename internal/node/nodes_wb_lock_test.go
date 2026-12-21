package node

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

const invWbLeftLock = "while a process relies on a lock its mount took under a session it left, the mount refuses its change, and once the process lets go it serves the next"

// wbLocker is two processes of node 4: a holds an fcntl lock of a file of its own, and once node 4
// holds a session newer than the one a locked under, b opens the file and truncates it, which must
// fail EIO; a lets go of the lock, which may fail EIO as its session is gone but lets go, and b
// truncates the file again, which must succeed (#73).
type wbLocker struct {
	w    *wbRun
	a, b *sim.Process
	// step is the next of its steps, op its last call's index in the history and by whom.
	step, op int
	by       *sim.Process
	// under is node 4's session when a took the lock, and from and to the time a relied on a lock
	// of a session node 4 left, to 0 while it still does; opened when b opened the file.
	under            uint64
	from, to, opened core.Tick
	// missed is set when a call failed EIO as node 4 took a new session while it ran, or b's
	// since b opened the file, which fences its handle; it ends the steps.
	missed bool
	err    error
}

// addLocker adds a wbLocker to node 4, with its file f<wbFiles>.
func (w *wbRun) addLocker() *wbLocker {
	l := &wbLocker{w: w, a: w.kern.Process(wbProcs + 1), b: w.kern.Process(wbProcs + 2)}
	w.locker, w.lockFile = l, 1
	w.s.Node(w.sr.id).AddActor(core.NodeID{Node: w.sr.id}, l)
	w.inv.Record(invWbLeftLock, &l.err)
	return l
}

func (l *wbLocker) Ready() bool {
	w := l.w
	if !w.started || l.err != nil || l.a.Busy() || l.b.Busy() || l.step == 8 {
		return false
	}
	return l.step != 3 || w.taken != l.under && w.taken != 0
}

func (l *wbLocker) Next(_ *core.Context, acts []core.Action) []core.Action {
	w := l.w
	if l.by != nil && l.check(w.hist.Ops()[l.op]) != nil {
		return acts
	}
	before := len(w.hist.Ops())
	l.by = nil
	switch l.step {
	case 0:
		l.by = l.a
		l.a.Open(fmt.Sprintf("f%d", wbFiles), 2)
	case 1:
		l.by = l.a
		l.a.Lock(true)
	case 2:
		l.under = w.taken
	case 3:
		l.by, l.opened = l.b, w.s.Time()
		l.b.Open(fmt.Sprintf("f%d", wbFiles), 2)
	case 4:
		l.by = l.b
		l.b.Truncate(8)
	case 5:
		l.by = l.a
		l.a.Lock(false)
	case 6:
		l.by = l.b
		l.b.Truncate(16)
	}
	if len(w.hist.Ops()) > before {
		l.op = before
	}
	l.step++
	w.drain()
	return acts
}

// check takes the result of op, the call of the step before, and records invWbLeftLock's break.
func (l *wbLocker) check(op sim.Op) error {
	e := l.by.Errno
	from := op.Invoke
	if l.by == l.b {
		from = l.opened
	}
	if l.step != 5 && e == int32(fsclient.EIO) && slices.ContainsFunc(l.w.takenAt[1:], func(t core.Tick) bool { return t > from && t <= op.Complete }) {
		if l.step >= 6 && l.to == 0 {
			l.to = l.w.s.Time()
		}
		l.step, l.missed = 7, true
		return nil
	}
	switch {
	case l.step == 5 && e != int32(fsclient.EIO):
		l.err = fmt.Errorf("at %d the mount answered errno %d, not EIO, to a truncate in session %d while a process relied on its lock of session %d", l.w.s.Time(), e, l.w.taken, l.under)
	case l.step == 6 && (e == 0 || e == int32(fsclient.EIO)):
		l.to = l.w.s.Time()
	case l.step != 5 && e != 0:
		l.err = fmt.Errorf("at %d the locker's call %+v before step %d failed errno %d", l.w.s.Time(), op, l.step, e)
	}
	return l.err
}

// relied reports whether op, not a read, ran while the locker relied on a lock of a session node 4
// left: the mount refuses every change then.
func (w *wbRun) relied(op sim.Op) bool {
	l := w.locker
	return l != nil && l.from != 0 && op.Input[0]&0xff != sim.FileRead && op.Complete >= l.from && (l.to == 0 || op.Invoke <= l.to)
}

// leftLock notes a session node 4 takes while the locker holds its lock: from then it relies on a
// lock of a session node 4 left.
func (l *wbLocker) leftLock(now core.Tick) {
	if l != nil && l.under != 0 && l.from == 0 {
		l.from = now
	}
}

// A client process stopped past its session lease while one of its processes holds an fcntl lock,
// which the control plane frees when it fences the session so another node may take it, refuses
// every change once continued under its new session until the process lets that lock go, and
// serves the next change after (#73).
func TestAStoppedClientProcessResumesWithItsLocksLeft(t *testing.T) {
	ran := 0
	seeds.Run(t, wbFirstSeed, 3, func(seed uint64) {
		w := newWbRun(t, seed)
		w.endPause = 2 * meta.SessionLease
		l := w.addLocker()
		if _, err := w.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		if l.step == 8 && !l.missed {
			ran++
		}
	})
	if seeds.Default() && ran == 0 {
		t.Fatal("no seed's locker ran its steps through a new session")
	}
}

// A truncate after the locker let go that fails EIO, with no session taken since b opened the file,
// breaks invWbLeftLock, though b opened it on the tick node 4 took that session, as the locker's
// step 3 does whenever it is ready at once.
func TestALockerCallFailingInTheSessionItOpenedInIsNotMissed(t *testing.T) {
	w := &wbRun{purgeRun: &purgeRun{nodesRun: &nodesRun{s: sim.New(1, sim.DefaultSettings())}}, takenAt: []core.Tick{100, 200, 300}}
	l := &wbLocker{w: w, b: &sim.Process{}, step: 7, opened: 300, from: 350, to: 400}
	l.by, l.b.Errno = l.b, int32(fsclient.EIO)
	l.check(sim.Op{Invoke: 450, Complete: 500})
	if l.missed || l.err == nil {
		t.Fatalf("missed %v, err %v: b's truncate after a let go failed EIO in the session b opened the file in", l.missed, l.err)
	}
}
