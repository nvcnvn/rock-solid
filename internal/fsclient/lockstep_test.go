package fsclient

import (
	"encoding/binary"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// SQLite's lock bytes of a database file.
const (
	sqlitePending    = 0x40000000
	sqliteReserved   = sqlitePending + 1
	sqliteShared     = sqlitePending + 2
	sqliteSharedSize = 510
)

// sqliteBusyWaits are SQLite's busy handler's sleeps in ms, the last repeated.
var sqliteBusyWaits = []core.Tick{1, 2, 5, 10, 15, 20, 25, 25, 25, 50, 50, 100}

// sqliteLocker is a connection beginning a write transaction as BEGIN IMMEDIATE does: a read lock
// of the shared bytes, then a write lock of the reserved byte; refused either, it lets go of both
// and sleeps its busy handler's next wait before trying again.
type sqliteLocker struct {
	h      *mount
	fh, id uint64
	unique uint64
	// step is what the locker waits on: 0 its shared lock, 1 its reserved one, 2 its unlock
	// after a refusal, 3 nothing more.
	step  int
	tries int
	got   core.Tick
}

// lockstepRun is two nodes' SQLite connections over one store and one clock, every read and Txn
// answered a round trip, give or take a tenth, after it is sent, and a polled read its wait later.
type lockstepRun struct {
	t       *testing.T
	rng     *rand.Rand
	now     core.Tick
	events  []lockEvent
	lockers []*sqliteLocker
	ino     uint64
	calls   sim.Calls
}

type lockEvent struct {
	at core.Tick
	f  func()
}

const lockstepRTT = core.Tick(1000)

func (r *lockstepRun) after(d core.Tick, f func()) {
	r.events = append(r.events, lockEvent{r.now + d, f})
}

func (r *lockstepRun) rtt() core.Tick {
	return lockstepRTT*9/10 + core.Tick(r.rng.Uint64N(uint64(lockstepRTT)/5))
}

// flush sends what h's machine asked for and hands each locker of h its reply.
func (r *lockstepRun) flush(h *mount) {
	for _, rd := range h.reads {
		d := r.rtt()
		if rd.Poll {
			d += max(PurgePoll, rd.After)
		}
		r.after(d, func() { r.call(h, func() { h.answerRead(rd) }) })
	}
	for _, s := range h.sent {
		r.after(r.rtt(), func() {
			r.call(h, func() {
				res := h.apply(s.Txn)
				h.m.TxnDone(&h.ctx, s.Token, &res, nil, &h.out)
			})
		})
	}
	h.reads, h.sent = nil, nil
	for _, l := range r.lockers {
		if l.h != h || l.unique == 0 {
			continue
		}
		i := slices.IndexFunc(h.replies, func(b []byte) bool { return binary.LittleEndian.Uint64(b[8:]) == l.unique })
		if i < 0 {
			continue
		}
		errno := -int32(binary.LittleEndian.Uint32(h.replies[i][4:]))
		h.replies = slices.Delete(h.replies, i, i+1)
		r.calls.Answer(l.id<<32 | l.unique)
		l.unique = 0
		r.answered(l, errno)
	}
}

func (r *lockstepRun) call(h *mount, f func()) {
	h.ctx.Now = r.now
	f()
	h.serve()
	r.flush(h)
}

func (r *lockstepRun) ask(l *sqliteLocker, start, end uint64, typ uint32) {
	r.call(l.h, func() {
		l.h.unique += 2
		l.unique = l.h.unique
		req := lk(fuseproto.OpSetlk, r.ino, l.fh, l.id, start, end, typ, false)
		req.Unique = l.unique
		r.calls.Open(l.id<<32|l.unique, "lock request", r.now)
		l.h.now++
		l.h.m.Request(&l.h.ctx, l.h.now, &req, &l.h.out)
	})
}

func (r *lockstepRun) answered(l *sqliteLocker, errno int32) {
	switch {
	case l.step == 0 && errno == 0:
		l.step = 1
		r.ask(l, sqliteReserved, sqliteReserved, fuseproto.LockWrite)
	case l.step == 1 && errno == 0:
		l.step, l.got = 3, r.now
		r.after(lockstepRTT, func() { r.ask(l, sqlitePending, sqliteShared+sqliteSharedSize-1, fuseproto.LockUnlock) })
	case l.step < 2 && errno == int32(EAGAIN):
		l.step = 2
		r.ask(l, sqlitePending, sqliteShared+sqliteSharedSize-1, fuseproto.LockUnlock)
	case l.step == 2 && errno == 0:
		l.step = 0
		r.after(1000*sqliteBusyWaits[min(l.tries, len(sqliteBusyWaits)-1)], func() { r.ask(l, sqliteShared, sqliteShared+sqliteSharedSize-1, fuseproto.LockRead) })
		l.tries++
	case l.step == 3:
	default:
		r.t.Fatalf("locker %d at step %d answered errno %d", l.id, l.step, errno)
	}
}

// TestLockersRetryingInStepOnTwoNodesGetThrough starts two SQLite connections on each of two nodes
// together, which widened locks make refuse each other's reserved lock: each node's shared key
// holds out the other's exclusive one, and a refused connection lets go and retries on SQLite's
// own schedule, the same on both nodes.
func TestLockersRetryingInStepOnTwoNodesGetThrough(t *testing.T) {
	var worst core.Tick
	seeds.Run(t, 1, 50, func(seed uint64) {
		r := runLockstep(t, seed, 0)
		for _, l := range r.lockers {
			if l.step != 3 {
				t.Fatalf("seed %d: locker %d had no transaction %d ms in, after %d tries", seed, l.id, lockstepBound/1000, l.tries)
			}
			worst = max(worst, l.got)
		}
		if err := r.calls.Unanswered(r.now); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
	t.Logf("the last first transaction began %d ms in", worst/1000)
}

// The lockstep run finds a lock request whose answer it lost still open, though its locker went on.
func TestADroppedAnswerFailsTheLockstepRun(t *testing.T) {
	if err := runLockstep(t, 1, 3).calls.Unanswered(lockstepBound); err == nil {
		t.Fatal("the run with its third answer dropped left no call open")
	}
}

const lockstepBound = core.Tick(1_000_000)

// runLockstep runs the lockstep run's seed for lockstepBound or until it goes quiet, its drop-th
// answer, counted from 1, left open among its calls.
func runLockstep(t *testing.T, seed uint64, drop int) *lockstepRun {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "db")
	b := otherNode(h)
	bfh := b.open(ino).Fh
	h.held, b.held = true, true
	r := &lockstepRun{t: t, rng: rand.New(rand.NewPCG(sim.Salted(seed), 0x5e9)), ino: ino}
	r.calls.Drop = drop
	for i, n := range []*mount{h, b, h, b} {
		f := fh
		if n == b {
			f = bfh
		}
		l := &sqliteLocker{h: n, fh: f, id: uint64(10 + i)}
		r.lockers = append(r.lockers, l)
		r.after(core.Tick(r.rng.Uint64N(uint64(lockstepRTT)/10)), func() {
			r.ask(l, sqliteShared, sqliteShared+sqliteSharedSize-1, fuseproto.LockRead)
		})
	}
	for len(r.events) > 0 && r.now <= lockstepBound {
		i := 0
		for j, e := range r.events {
			if e.at < r.events[i].at {
				i = j
			}
		}
		e := r.events[i]
		r.events = slices.Delete(r.events, i, i+1)
		r.now = e.at
		e.f()
	}
	return r
}

// An owner's exclusive lock request whose Txn fails a check, as another node took a shared key after
// its scan, goes again from its scan while the close's release of the owner's shared lock waits
// behind it: the release waits for it, so it must not wait for the release, and both are answered.
func TestALockGoingAgainIsNotHeldBehindItsOwnersReleaseWaitingForIt(t *testing.T) {
	a := newMount(t, Config{})
	ino, fh := a.create(meta.RootInode, "f")
	b := sessionNode(a, 8, chunkstore.SessionTable{Version: 2, Acked: 2, Next: 10, Live: []uint64{7, 8}})
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, 9, fuseproto.LockRead, false)))
	a.held = true
	u := a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 100, 199, fuseproto.LockWrite, false))
	for len(a.reads) > 0 {
		rd := a.reads[0]
		a.reads = a.reads[1:]
		a.answerRead(rd)
		a.serve()
	}
	if len(a.sent) != 1 {
		t.Fatalf("%d Txns sent, want the lock's", len(a.sent))
	}
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, b.open(ino).Fh, 3, 200, 299, fuseproto.LockRead, false)))
	a.ok(a.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 1}))
	a.held = false
	for len(a.reads)+len(a.sent) > 0 {
		if len(a.sent) > 0 {
			s := a.sent[0]
			a.sent = a.sent[1:]
			a.answerTxn(s)
		} else {
			rd := a.reads[0]
			a.reads = a.reads[1:]
			a.answerRead(rd)
		}
		a.serve()
	}
	if n := a.m.Pending(); n != 0 {
		t.Fatalf("%d requests wait for good: the lock going again waits behind its owner's release, which waits for it", n)
	}
	a.errno(u, EAGAIN)
}
