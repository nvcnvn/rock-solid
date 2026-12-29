package fsclient

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"runtime"
	"slices"
	"strings"
	"testing"
	"weak"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

const (
	invLockHolder = "at most one lock holder of each kind"
	invLockOrder  = "a lock reaches its next holder only once every node holds its old holder's fence"
	invLeftLock   = "a mount changes nothing while a process relies on a lock of a session it left"
	invLockFloor  = "a successor that gives back or downgrades its predecessor's lock leaves the lock floor at least the version that committed its incarnation"
	invKeyNeed    = "once no request is pending, with the owners still holding their locks, each session's key of a file's kind of lock is the strongest mode its owners hold"
	// keyLeft is the healed run's failure for a key that outlives every lock of its session.
	keyLeft = "is left with no process holding a lock"
)

// lockRun is three nodes' machines over one store, whose processes take fcntl locks of one file
// whole, or with ranges set of byte 0, byte 1 or the whole file, and an unlock of the whole file or
// a close lets go of them; with flocks set, some take flocks of the file instead, each through an
// open file of its own, which an unlock or the open file's RELEASE lets go of, so both kinds' keys
// change beside each other. Every read and Txn is answered in random order, polls among them, the run's
// session table fences a node's session, acknowledges the fence late and reaches each node late,
// a fenced node takes a new session, its processes relying on their locks until they unlock or
// close, and a node's daemon restarts: the run's table lists its successor's incarnation, which
// reaches the node late, the successor adopts the
// handles and locks of the predecessor's last state, and the kernel resends each request left
// unanswered, and its interrupt. Each of the dead daemon's Txns in flight applies before the
// successor starts or, one that puts no key, at a later step; one that puts a key may never apply,
// as a late Put can leak a key (the checklist's "A dead daemon's late lock Put"), but a late
// unlock must not free one. A daemon may also stop within a pass, before it writes its state, so
// the pass's Txns and replies never leave.
type lockRun struct {
	t    *testing.T
	rng  *rand.Rand
	lrng *rand.Rand
	crng *rand.Rand
	// ranges, when set, draws each lock's range, and errs the lock changes answered with an error (answer).
	ranges, errs *rand.Rand
	inv          sim.Invariants
	nodes        []*lockNode
	owners       []*runOwner
	ino          uint64
	tab          chunkstore.SessionTable
	fencedAt     map[uint64]uint64
	plant        plants
	// orderErr is the first grant invLockOrder found too early, floorErr the first release
	// invLockFloor found leaving too old a floor.
	// needErr is the first key heal found, once quiet, of another mode than its owners need.
	orderErr, floorErr, needErr error
	// incAt is the version of the run's table that listed each successor's incarnation, by
	// session and incarnation.
	incAt map[[2]uint64]uint64
	// tape records the run's requests, answers and faults, by owner and node, for the steps a
	// failure names; sessions is the node that took each session.
	tape     *sim.Tape
	sessions map[uint64]int
	// late are dead daemons' Txns still in flight.
	late []lateTxn
	// calls are the owners' requests waiting on an answer, opened at the step they wait at.
	calls sim.Calls
	steps core.Tick

	grants, blocked, flocks, deadlocks, fences, restarts, resent, interrupts, crashes int
	// parked counts the times a table listing a successor's incarnation woke its unlocks of adopted
	// locks, which waited for one, and floored the adopted releases invLockFloor checked.
	parked, floored int
	// landed and lost count the lock changes answered with an error that landed, and that did not.
	landed, lost int
}

type lateTxn struct {
	n *lockNode
	t *meta.Txn
}

// lockNode is a node's daemon and the state it last wrote for a successor.
type lockNode struct {
	h  *mount
	fh uint64
	hs []Handle
	ls []Lock
}

// runOwner is a process's lock owner: the mode it relies on of bytes 0 and 1, from its lock's
// answer until it asks to weaken it, whether it relies on a lock its node's session left, until it unlocks or closes,
// and the request it waits on, Unique 0 for none, interrupted once intr. A flock owner is an open
// file, fh, 0 until its OPEN is answered. free is the run's last step it relied on no lock and
// waited on nothing. failed is set while its last request's change was answered with an error, until it unlocks or closes.
type runOwner struct {
	node    int
	id      uint64
	modes   [2]byte
	left    bool
	failed  bool
	pending fuseproto.Request
	intr    bool
	flock   bool
	fh      uint64
	free    core.Tick
}

func (o *runOwner) holds() bool { return o.modes != [2]byte{} }

// call names o's pending request among the run's calls: a resend keeps its unique.
func (o *runOwner) call() uint64 {
	return o.id<<32 | o.pending.Unique&^fuseproto.UniqueResend&(1<<32-1)
}

// set gives the owner's bytes of [start, end] mode, or the weaker of mode and theirs when weaken.
func (o *runOwner) set(start, end uint64, mode byte, weaken bool) {
	for b := range o.modes {
		if uint64(b) >= start && uint64(b) <= end && (!weaken || mode < o.modes[b]) {
			o.modes[b] = mode
		}
	}
}

// takeFlocks draws each owner's kind of lock.
func (r *lockRun) takeFlocks(seed uint64) {
	kinds := rand.New(rand.NewPCG(seed, 0xf10c))
	for _, o := range r.owners {
		o.flock = kinds.IntN(2) == 0
	}
}

func newLockRun(t *testing.T, seed uint64, p plants) *lockRun {
	h := newMount(t, Config{})
	r := &lockRun{t: t, rng: rand.New(rand.NewPCG(sim.Salted(seed), 0x10c5)), lrng: rand.New(rand.NewPCG(sim.Salted(seed), 0x1a7e)), crng: rand.New(rand.NewPCG(sim.Salted(seed), 0xc4a5)), plant: p, fencedAt: map[uint64]uint64{}, incAt: map[[2]uint64]uint64{}}
	var fh uint64
	r.ino, fh = h.create(meta.RootInode, "db")
	r.tab = chunkstore.SessionTable{Version: 1, Acked: 1, Next: 10, Live: []uint64{7, 8, 9}, Incs: []uint64{1, 1, 1}}
	for i := range 3 {
		n := &lockNode{h: h, fh: fh}
		if i > 0 {
			other := *h
			other.m, other.out, other.replies = New(Config{Volume: vol, Session: uint64(7 + i), Mount: 1, SlotLimit: 1 << 20}), Output{}, nil
			other.m.left = meta.SessionLease
			other.m.node(meta.RootInode).attr = rootAttr
			n.h = &other
			n.fh = n.h.open(r.ino).Fh
		}
		r.nodes = append(r.nodes, n)
		for k := range 2 {
			r.owners = append(r.owners, &runOwner{node: i, id: uint64(100*(i+1) + k)})
		}
	}
	for _, n := range r.nodes {
		n.h.m.plant = p
		n.h.m.SetSessions(&r.tab)
		n.h.held, n.h.replies = true, nil
		n.hs, n.ls = n.h.m.Handles(nil), n.h.m.Locks(nil)
	}
	r.tape, r.sessions = sim.NewTapeOn(func() core.Tick { return r.steps }), map[uint64]int{7: 0, 8: 1, 9: 2}
	if lockTapeOff {
		r.tape = nil
	}
	r.inv.Dump(func(b []byte) []byte {
		if r.tape == nil {
			return b
		}
		for _, st := range r.tape.Steps[max(0, len(r.tape.Steps)-80):] {
			b = fmt.Appendf(b, "%s\n", st.What)
		}
		return b
	})
	r.inv.Register(invLockHolder, r.oneHolder)
	r.inv.Register(invLockOrder, func() error { return r.orderErr })
	r.inv.Register(invLeftLock, r.leftKept)
	r.inv.Register(invLockFloor, func() error { return r.floorErr })
	r.inv.Register(invKeyNeed, func() error { return r.needErr })
	return r
}

func (r *lockRun) live(n *lockNode) bool {
	_, ok := slices.BinarySearch(r.tab.Live, n.h.m.cfg.Session)
	return ok
}

func (r *lockRun) oneHolder() error {
	for i := range 4 {
		b, flock := i%2, i >= 2
		var shared, excl []uint64
		for _, o := range r.owners {
			if !r.live(r.nodes[o.node]) || o.flock != flock {
				continue
			}
			switch o.modes[b] {
			case meta.LockShared:
				shared = append(shared, o.id)
			case meta.LockExclusive:
				excl = append(excl, o.id)
			}
		}
		if len(excl) > 1 || len(excl) == 1 && len(shared) > 0 {
			return lockErrorf(r.ownerFacts(append(excl, shared...)...), "owners %v hold exclusive locks of byte %d beside shared ones of %v", excl, b, shared)
		}
	}
	return nil
}

// leftKept checks that a node whose process relies on a lock of a session the node left holds it
// as left, so its mount changes nothing.
func (r *lockRun) leftKept() error {
	for _, o := range r.owners {
		if o.left && !slices.ContainsFunc(r.nodes[o.node].h.m.leftLocks, func(l Lock) bool { return l.Owner == o.id }) {
			return lockErrorf(r.ownerFacts(o.id), "owner %d relies on a lock of a session its node left, which the mount does not keep", o.id)
		}
	}
	return nil
}

// apply applies t for n, first checking that a lock key it puts for a live session meets only
// keys of sessions whose fence is acknowledged.
func (r *lockRun) apply(n *lockNode, t *meta.Txn) meta.Result {
	before := lockKeys(n.h, r.ino)
	res := n.h.apply(t)
	if res.FailedCheck != -1 || r.orderErr != nil {
		return res
	}
	for _, op := range t.Ops {
		var k meta.Key
		if op.Kind != meta.OpPut || meta.DecodeKey(op.Key, &k) != nil || k.Tag != meta.InodeLock {
			continue
		}
		if _, live := slices.BinarySearch(r.tab.Live, k.Session); !live {
			continue
		}
		for _, b := range before {
			if b.Session == k.Session || b.Mode&meta.LockFlock != k.Mode&meta.LockFlock ||
				b.Mode&^meta.LockFlock != meta.LockExclusive && k.Mode&^meta.LockFlock != meta.LockExclusive {
				continue
			}
			if at := r.fencedAt[b.Session]; at == 0 || r.tab.Acked < at {
				r.orderErr = lockErrorf(r.sessionFacts(k.Session, b.Session), "session %d took a mode %d key beside session %d's mode %d, fenced at version %d, acknowledged %d", k.Session, k.Mode, b.Session, b.Mode, at, r.tab.Acked)
			}
		}
	}
	return res
}

// floorKept checks, once n's release of a lock key it adopted from its predecessor, or its
// downgrade from exclusive to shared, applied, that
// the file's floor of that kind is at least the version of the run's table that listed n's
// incarnation: the next holder names the floor, so a storage node orders its writes only once it
// refuses the predecessor's late ones.
func (r *lockRun) floorKept(n *lockNode, t *meta.Txn, res meta.Result) {
	m := n.h.m
	if res.FailedCheck != -1 || r.floorErr != nil {
		return
	}
	for _, op := range t.Ops {
		var k meta.Key
		if op.Kind != meta.OpDelete || meta.DecodeKey(op.Key, &k) != nil || k.Tag != meta.InodeLock || k.Session == 0 {
			continue
		}
		kind := k.Mode & meta.LockFlock
		v := r.incAt[[2]uint64{k.Session, m.inc}]
		fl := m.fileLocks(k.Inode, kind, false)
		if v == 0 || fl == nil || !fl.adopted || slices.ContainsFunc(t.Ops, func(p meta.Op) bool {
			var pk meta.Key
			return p.Kind == meta.OpPut && meta.DecodeKey(p.Key, &pk) == nil && pk.Session == k.Session && pk.Mode&meta.LockFlock == kind && pk.Mode >= k.Mode
		}) {
			continue
		}
		r.floored++
		if f := storeFloor(n.h, k.Inode, kind); f < v {
			r.floorErr = lockErrorf(r.sessionFacts(k.Session), "session %d's incarnation %d, listed at version %d, gave back its predecessor's key of kind %d, leaving the lock floor %d", k.Session, m.inc, v, kind, f)
		}
	}
}

// storeFloor is the floor key of ino's locks of kind in h's store, 0 for none.
func storeFloor(h *mount, ino uint64, kind byte) uint64 {
	var res meta.ScanResult
	if err := h.s.Scan(h.m.bound(nil, ino, meta.InodeLock), h.m.bound(nil, ino, meta.InodeLock+1), 100, &res); err != nil {
		h.t.Fatal(err)
	}
	var hs []meta.Holder
	for _, kv := range res.KVs {
		var k meta.Key
		if meta.DecodeKey(kv.Key, &k) == nil {
			hs = append(hs, meta.Holder{Session: k.Session, Mode: k.Mode, Value: kv.Value})
		}
	}
	return meta.LockFloor(hs, kind)
}

// know hands n the run's table, and runs n's unlocks of adopted locks waiting for one that lists
// its incarnation, as Mount.SetSession does each pass.
func (r *lockRun) know(n *lockNode) {
	m := n.h.m
	m.SetSessions(&r.tab)
	if m.incWait && m.incAt != 0 {
		r.parked++
		r.note(r.nodeOf(n), 0, "session %d's table lists its incarnation %d at version %d", m.cfg.Session, m.inc, m.incAt)
		m.incListed(&n.h.out)
		n.h.serve()
	}
}

func (r *lockRun) runLocks() error {
	for range 600 {
		r.steps++
		r.step()
		if err := r.settle(); err != nil {
			return r.sliced(err)
		}
		for _, o := range r.owners {
			if !o.holds() && !o.left && o.pending.Unique == 0 {
				o.free = core.Tick(r.steps)
			}
		}
	}
	return r.sliced(r.heal())
}

func (r *lockRun) step() {
	n := r.nodes[r.rng.IntN(len(r.nodes))]
	switch x := r.rng.IntN(100); {
	case x < 30:
		o := r.owners[r.rng.IntN(len(r.owners))]
		n = r.nodes[o.node]
		before := tokens(n.h.sent)
		r.ask(o)
		r.mayCrash(n, before)
	case x < 70:
		before := tokens(n.h.sent)
		r.deliver(n, false)
		r.mayCrash(n, before)
	case x < 78:
		r.deliver(n, true)
	case x < 82:
		r.interrupt(r.owners[r.rng.IntN(len(r.owners))])
	case x < 87:
		r.know(n)
	case x < 89:
		r.fence(n)
	case x < 92:
		r.tab.Acked = r.tab.Version
	case x < 95:
		if !r.live(n) {
			r.newSession(n)
		}
	case x < 97:
		r.restart(n)
	case x < 99:
		r.applyLate()
	}
}

func tokens(sent []TxnSend) []uint64 {
	var ts []uint64
	for _, s := range sent {
		ts = append(ts, s.Token)
	}
	return ts
}

// mayCrash stops n's daemon, now and then, in the pass that ran after it held the Txns of tokens
// before: its state is not written, so the pass's Txns never left, as the daemon sends them only
// after the state, and its replies are lost, so the kernel resends their requests.
func (r *lockRun) mayCrash(n *lockNode, before []uint64) {
	if r.crng.IntN(80) != 0 {
		return
	}
	n.h.sent = slices.DeleteFunc(n.h.sent, func(s TxnSend) bool { return !slices.Contains(before, s.Token) })
	n.h.replies = n.h.replies[:0]
	r.crashes++
	r.note(r.nodeOf(n), 0, "session %d stops before writing its state", n.h.m.cfg.Session)
	r.restart(n)
}

// applyLate applies one of the dead daemons' Txns still in flight.
func (r *lockRun) applyLate() {
	if len(r.late) == 0 {
		return
	}
	i := r.lrng.IntN(len(r.late))
	l := r.late[i]
	r.late = slices.Delete(r.late, i, i+1)
	res := r.apply(l.n, l.t)
	r.note(r.nodeOf(l.n), 0, "a dead daemon's Txn %v lands late, answered %d, keys now %+v", l.t.Ops, res.FailedCheck, lockKeys(l.n.h, r.ino))
}

// fh is the open file o locks through: its own for a flock, its node's for an fcntl lock.
func (r *lockRun) fh(o *runOwner) uint64 {
	if o.flock {
		return o.fh
	}
	return r.nodes[o.node].fh
}

// closing is a flock owner's close of an open file its node's session left, whose unlock fails
// but whose RELEASE lets go of a lock taken through it by a request the new session served.
func (r *lockRun) closing(o *runOwner) (fuseproto.Request, bool) {
	m := r.nodes[o.node].h.m
	if h := m.handles[o.fh]; !o.flock || h == nil || h.session == m.cfg.Session {
		return fuseproto.Request{}, false
	}
	req := fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: r.ino, Fh: o.fh, LockOwner: o.id, OpFlags: fuseproto.ReleaseFlockUnlock}
	o.fh, o.left, o.modes = 0, false, [2]byte{}
	return req, true
}

// ask has o, waiting on nothing, lock, unlock or close; a flock owner opens its file first, and
// closes it once its node took a new session, as the handle then fails.
func (r *lockRun) ask(o *runOwner) {
	n := r.nodes[o.node]
	if o.pending.Unique != 0 {
		return
	}
	fh := r.fh(o)
	var req fuseproto.Request
	x := r.rng.IntN(10)
	closing, closes := r.closing(o)
	switch {
	case o.flock && fh == 0:
		req = fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: r.ino, Flags: 2}
	case closes:
		req = closing
	case x < 4 && (o.holds() || o.left || o.failed):
		req = lk(fuseproto.OpSetlk, r.ino, fh, o.id, 0, wholeFile, fuseproto.LockUnlock, o.flock)
		o.left = false
	case x < 5 && (o.holds() || o.left || o.failed) && o.flock:
		o.left = false
		req, o.fh = fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: r.ino, Fh: fh, LockOwner: o.id, OpFlags: fuseproto.ReleaseFlockUnlock}, 0
	case x < 5 && (o.holds() || o.left || o.failed):
		o.left = false
		req = fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: r.ino, Fh: fh, LockOwner: o.id}
	default:
		typ := uint32(fuseproto.LockRead)
		if r.rng.IntN(2) == 0 {
			typ = fuseproto.LockWrite
		}
		op := fuseproto.OpSetlk
		if r.rng.IntN(2) == 0 {
			op = fuseproto.OpSetlkw
		}
		start, end := uint64(0), uint64(wholeFile)
		if r.ranges != nil && !o.flock {
			if b := r.ranges.Uint64N(3); b < 2 {
				start, end = b, b
			}
		}
		req = lk(op, r.ino, fh, o.id, start, end, typ, o.flock)
	}
	switch req.Opcode {
	case fuseproto.OpFlush, fuseproto.OpRelease:
		o.modes, o.failed = [2]byte{}, false
	case fuseproto.OpSetlk, fuseproto.OpSetlkw:
		// Linux drops a flock before it upgrades it.
		if o.flock && lockMode(req.Lock.Type) > o.modes[0] {
			o.modes = [2]byte{}
		}
		o.set(req.Lock.Start, req.Lock.End, lockMode(req.Lock.Type), true)
		o.failed = o.failed && lockMode(req.Lock.Type) != 0
	}
	n.h.unique += 2
	req.Unique = n.h.unique
	r.note(r.nodeOf(n), o.id, "session %d: owner %d sends %s", n.h.m.cfg.Session, o.id, requestName(&req))
	o.pending, o.intr = req, false
	n.h.now++
	n.h.m.Request(&n.h.ctx, n.h.now, &req, &n.h.out)
	n.h.serve()
}

func (r *lockRun) interrupt(o *runOwner) {
	if o.pending.Opcode != fuseproto.OpSetlkw || o.intr {
		return
	}
	o.intr = true
	r.interrupts++
	r.note(o.node, o.id, "owner %d interrupts %s", o.id, uniqueName(o.pending.Unique))
	r.nodes[o.node].h.send(fuseproto.Request{Opcode: fuseproto.OpInterrupt, Interrupted: o.pending.Unique})
}

// deliver answers one of n's reads or Txns in hand, or one of its polls.
func (r *lockRun) deliver(n *lockNode, poll bool) {
	h := n.h
	var reads []int
	for i, rd := range h.reads {
		if rd.Poll == poll {
			reads = append(reads, i)
		}
	}
	k := len(reads)
	if !poll {
		k += len(h.sent)
	}
	if k == 0 {
		return
	}
	if i := r.rng.IntN(k); i < len(reads) {
		rd := h.reads[reads[i]]
		h.reads = slices.Delete(h.reads, reads[i], reads[i]+1)
		h.answerRead(rd)
		r.tape.Record(r.ino, 0, r.nodeOf(n), "session %d: read answered (poll %v)", h.m.cfg.Session, poll)
	} else {
		s := h.sent[i-len(reads)]
		h.sent = slices.Delete(h.sent, i-len(reads), i-len(reads)+1)
		if r.errs != nil && r.failTxn(n, s) {
			return
		}
		res := r.apply(n, s.Txn)
		r.floorKept(n, s.Txn, res)
		r.tape.Record(r.ino, 0, r.nodeOf(n), "session %d: Txn %v answered %d, keys now %+v", h.m.cfg.Session, s.Txn.Ops, res.FailedCheck, lockKeys(h, r.ino))
		h.m.TxnDone(&h.ctx, s.Token, &res, nil, &h.out)
	}
	h.serve()
}

// fence ends n's session in the run's table, unacknowledged.
func (r *lockRun) fence(n *lockNode) {
	s := n.h.m.cfg.Session
	if i, ok := slices.BinarySearch(r.tab.Live, s); ok {
		r.tab.Live, r.tab.Incs = slices.Delete(r.tab.Live, i, i+1), slices.Delete(r.tab.Incs, i, i+1)
		r.tab.Version++
		r.fencedAt[s] = r.tab.Version
		r.fences++
		r.note(r.nodeOf(n), 0, "session %d fenced at %d", s, r.tab.Version)
	}
}

// newSession has n, fenced, take a new session: its processes' locks are gone, though each relies
// on its own until it unlocks or closes, and they open the file again, as the old handle fails.
func (r *lockRun) newSession(n *lockNode) {
	id := r.tab.Next
	r.tab.Next++
	r.tab.Live, r.tab.Incs = append(r.tab.Live, id), append(r.tab.Incs, 1)
	r.tab.Version++
	for _, o := range r.owners {
		if r.nodes[o.node] == n {
			o.left, o.modes = o.left || o.holds(), [2]byte{}
		}
	}
	r.sessions[id] = r.nodeOf(n)
	r.note(r.nodeOf(n), 0, "session %d takes new session %d", n.h.m.cfg.Session, id)
	n.h.m.SetSession(id, &n.h.out)
	n.h.serve()
	n.h.held = false
	u := n.h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: r.ino, Flags: 2})
	n.h.held = true
	answered := func(b []byte) bool { return le.Uint64(b[8:]) == u }
	// A flock owner's OPEN in flight holds the inode, which the open waits behind.
	for !slices.ContainsFunc(n.h.replies, answered) && (len(n.h.sent) > 0 || slices.ContainsFunc(n.h.reads, func(rd Read) bool { return !rd.Poll })) {
		r.deliver(n, false)
	}
	op, err := fuseproto.DecodeOpen(n.h.ok(u))
	if err != nil {
		r.t.Fatal(err)
	}
	n.fh = op.Fh
	n.h.replies = slices.DeleteFunc(n.h.replies, answered)
}

// restart replaces n's daemon by a successor adopting its last state, after some of its Txns in
// flight applied, and resends each request left unanswered.
func (r *lockRun) restart(n *lockNode) {
	h := n.h
	for _, s := range h.sent {
		switch {
		case r.rng.IntN(2) == 0:
			r.floorKept(n, s.Txn, r.apply(n, s.Txn))
			r.tape.Record(r.ino, 0, r.nodeOf(n), "session %d: Txn %v applied as its daemon stops", h.m.cfg.Session, s.Txn.Ops)
		case !slices.ContainsFunc(s.Txn.Ops, func(op meta.Op) bool { return op.Kind == meta.OpPut }):
			r.late = append(r.late, lateTxn{n, s.Txn})
		}
	}
	r.note(r.nodeOf(n), 0, "session %d restarts with locks %+v", h.m.cfg.Session, n.ls)
	h.reads, h.sent = nil, nil
	old := h.m
	r.restarts++
	h.m = New(old.cfg)
	h.m.left, h.m.plant, h.m.nextFh = meta.SessionLease, r.plant, 1<<40+uint64(r.restarts)<<20
	h.m.lockVal, h.m.inc = []byte{byte(r.restarts)}, uint64(r.restarts)+1
	if i, ok := slices.BinarySearch(r.tab.Live, old.cfg.Session); ok {
		r.tab.Version++
		r.tab.Incs[i] = h.m.inc
		r.incAt[[2]uint64{old.cfg.Session, h.m.inc}] = r.tab.Version
	}
	h.m.sessions, h.m.sessKnown = old.sessions, old.sessKnown
	h.m.sessions.Live = slices.Clone(old.sessions.Live)
	h.m.node(meta.RootInode).attr = rootAttr
	h.m.adopt(n.hs, &h.out)
	h.m.adoptLocks(n.ls, &h.out)
	h.serve()
	for _, o := range r.owners {
		if r.nodes[o.node] != n || o.pending.Unique == 0 {
			continue
		}
		o.pending.Unique |= fuseproto.UniqueResend
		r.resent++
		r.note(r.nodeOf(n), o.id, "session %d: owner %d resends %s", h.m.cfg.Session, o.id, requestName(&o.pending))
		h.now++
		req := o.pending
		h.m.Request(&h.ctx, h.now, &req, &h.out)
		h.serve()
		if o.intr {
			h.send(fuseproto.Request{Opcode: fuseproto.OpInterrupt, Interrupted: o.pending.Unique})
		}
	}
}

// settle takes each node's replies, after the state its daemon writes before them, and checks
// the invariants.
func (r *lockRun) settle() error {
	for _, o := range r.owners {
		if o.pending.Unique != 0 {
			r.calls.Open(o.call(), "owner's request", r.steps)
		}
	}
	for _, n := range r.nodes {
		if n.h.m.changed {
			n.hs, n.ls, n.h.m.changed = n.h.m.Handles(n.hs[:0]), n.h.m.Locks(n.ls[:0]), false
		}
		for _, b := range n.h.replies {
			u := le.Uint64(b[8:])
			if u == 0 {
				continue
			}
			i := slices.IndexFunc(r.owners, func(o *runOwner) bool {
				return r.nodes[o.node] == n && o.pending.Unique&^fuseproto.UniqueResend == u&^fuseproto.UniqueResend
			})
			if i < 0 {
				return lockErrorf(r.sessionFacts(n.h.m.cfg.Session), "a reply %x to %d at session %d, which no process waits on", b, u, n.h.m.cfg.Session)
			}
			o := r.owners[i]
			r.note(r.nodeOf(n), o.id, "session %d: owner %d's %s answered %s", n.h.m.cfg.Session, o.id, uniqueName(u), errnoName(fuseproto.Errno(-int32(le.Uint32(b[4:])))))
			switch errno := fuseproto.Errno(-int32(le.Uint32(b[4:]))); {
			case errno == 0 && o.pending.Opcode == fuseproto.OpOpen:
				op, err := fuseproto.DecodeOpen(b[fuseproto.OutHeaderSize:])
				if err != nil {
					return err
				}
				o.fh = op.Fh
			case errno == 0 && (o.pending.Opcode == fuseproto.OpSetlk || o.pending.Opcode == fuseproto.OpSetlkw):
				o.set(o.pending.Lock.Start, o.pending.Lock.End, lockMode(o.pending.Lock.Type), false)
				if o.pending.Lock.Type != fuseproto.LockUnlock {
					r.grants++
					if o.pending.Opcode == fuseproto.OpSetlkw {
						r.blocked++
					}
					if o.flock {
						r.flocks++
					}
				}
			case errno == EDEADLK:
				r.deadlocks++
			case errno == 0, errno == EAGAIN, errno == EINTR, errno == EIO:
			default:
				return lockErrorf(r.ownerFacts(o.id), "owner %d's request %+v failed with errno %d", o.id, o.pending, errno)
			}
			r.calls.Answer(o.call())
			o.pending, o.intr = fuseproto.Request{}, false
		}
		n.h.replies = n.h.replies[:0]
	}
	return r.inv.Check()
}

// heal stops the faults: every fenced node takes a new session, every fence is acknowledged and
// known, and each blocked process is interrupted; once no request is pending, with the holders
// still holding, it checks invKeyNeed, then each process lets go, until no request is left and no
// live session holds a key.
func (r *lockRun) heal() error {
	r.errs = nil
	for len(r.late) > 0 {
		r.applyLate()
	}
	for _, n := range r.nodes {
		if !r.live(n) {
			r.newSession(n)
		}
	}
	r.tab.Acked = r.tab.Version
	for _, n := range r.nodes {
		r.know(n)
	}
	checked := false
	for range 200 {
		for _, o := range r.owners {
			switch {
			case o.pending.Unique == 0 && (o.failed || checked && (o.holds() || o.left)):
				o.failed = false
				n := r.nodes[o.node]
				var closes bool
				if o.pending, closes = r.closing(o); !closes {
					o.modes, o.left, o.pending = [2]byte{}, false, lk(fuseproto.OpSetlk, r.ino, r.fh(o), o.id, 0, wholeFile, fuseproto.LockUnlock, o.flock)
				}
				o.pending.Unique = n.h.send(o.pending)
			case o.pending.Opcode == fuseproto.OpSetlkw && !o.intr:
				r.interrupt(o)
			}
		}
		for _, n := range r.nodes {
			for len(n.h.sent) > 0 || slices.ContainsFunc(n.h.reads, func(rd Read) bool { return !rd.Poll }) {
				r.deliver(n, false)
			}
			r.deliver(n, true)
		}
		if err := r.settle(); err != nil {
			return err
		}
		idle := !slices.ContainsFunc(r.owners, func(o *runOwner) bool { return o.pending.Unique != 0 || o.failed })
		for _, n := range r.nodes {
			idle = idle && n.h.m.Pending() == 0
		}
		if idle && !checked {
			checked, r.needErr = true, r.keysNeeded()
			if err := r.inv.Check(); err != nil {
				return err
			}
		}
		quiet := idle && !slices.ContainsFunc(r.owners, func(o *runOwner) bool { return o.holds() || o.left })
		if quiet {
			for _, n := range r.nodes {
				if len(n.h.m.leftLocks) > 0 {
					var owners []uint64
					for _, l := range n.h.m.leftLocks {
						owners = append(owners, l.Owner)
					}
					return lockErrorf(r.ownerFacts(owners...), "session %d keeps left locks %+v that no process relies on", n.h.m.cfg.Session, n.h.m.leftLocks)
				}
			}
			for _, k := range lockKeys(r.nodes[0].h, r.ino) {
				if slices.ContainsFunc(r.nodes, func(n *lockNode) bool { return n.h.m.cfg.Session == k.Session }) {
					return lockErrorf(r.keyFacts(k.Session, k.Mode), "session %d's key of mode %d %s", k.Session, k.Mode, keyLeft)
				}
			}
			return r.calls.Unanswered(r.steps)
		}
	}
	var left []string
	for _, n := range r.nodes {
		left = append(left, fmt.Sprintf("session %d: %d requests", n.h.m.cfg.Session, n.h.m.Pending()))
	}
	for _, o := range r.owners {
		if o.pending.Unique != 0 {
			left = append(left, fmt.Sprintf("owner %d waits on %d", o.id, o.pending.Unique))
		}
	}
	return errors.New("the healed run never went quiet: " + strings.Join(left, ", "))
}

// keysNeeded checks that each node's session holds, of each kind of lock of the run's file, a key
// of the strongest mode its owners hold, and none when they hold none.
func (r *lockRun) keysNeeded() error {
	keys := lockKeys(r.nodes[0].h, r.ino)
	for _, n := range r.nodes {
		for _, kind := range []byte{0, meta.LockFlock} {
			var need byte
			for _, fl := range n.h.m.locks {
				if fl.ino == r.ino && fl.kind == kind {
					need = fl.need()
				}
			}
			var have byte
			held := 0
			for _, k := range keys {
				if k.Session == n.h.m.cfg.Session && k.Mode&meta.LockFlock == kind {
					have, held = max(have, k.Mode&^meta.LockFlock), held+1
				}
			}
			if have != need || held > 1 {
				return lockErrorf(r.keyFacts(n.h.m.cfg.Session, kind|have), "session %d holds %d keys of kind %d, the strongest of mode %d, while its owners need mode %d", n.h.m.cfg.Session, held, kind, have, need)
			}
		}
	}
	return nil
}

// newMixedLockRun is the lock run whose owners take flocks or fcntl locks as the seed draws, and
// whose odd seeds lock byte ranges, so fcntl owners of one node hold disjoint bytes beside each
// other.
func newMixedLockRun(t *testing.T, seed uint64) *lockRun {
	r := newLockRun(t, seed, plants{})
	r.takeFlocks(seed)
	if seed%2 == 1 {
		r.ranges = rand.New(rand.NewPCG(sim.Salted(seed), 0x5a9e))
	}
	return r
}

// The run's own checks of the keys at its end can fail: a key of a mode no owner needs breaks invKeyNeed, and a flock's key left at its
// file's last close is found once no process holds a lock.
func TestTheLockRunSeesAKeyNoOwnerNeeds(t *testing.T) {
	r := newLockRun(t, 1, plants{})
	k, err := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: r.ino, Tag: meta.InodeLock, Mode: meta.LockShared, Session: 7})
	if err != nil {
		t.Fatal(err)
	}
	r.nodes[0].h.apply(&meta.Txn{Ops: []meta.Op{{Kind: meta.OpPut, Key: k, Value: []byte{0, 0, 0, 0, 0, 0, 0, 1}}}})
	if err := r.heal(); err == nil || !strings.Contains(err.Error(), invKeyNeed) {
		t.Errorf("a key that no owner needs: %v", err)
	}
	if !seeds.Catch(t, nil, 160, seeds.For(6, 300), func(seed uint64) (bool, error) {
		r := newLockRun(t, seed, plants{flockReleaseLost: true})
		r.takeFlocks(seed)
		err := r.runLocks()
		return err != nil && strings.Contains(err.Error(), keyLeft), err
	}) {
		t.Errorf("no run found a flock's key that outlives its last close: %q", keyLeft)
	}
}

func TestTheLockRunKeepsItsInvariants(t *testing.T) {
	var grants, blocked, flocks, deadlocks, fences, restarts, resent, interrupts, crashes, parked, floored, parkedSeeds, all int
	run := func(seed uint64) {
		r := newMixedLockRun(t, seed)
		if err := r.runLocks(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		grants, blocked, flocks, deadlocks = grants+r.grants, blocked+r.blocked, flocks+r.flocks, deadlocks+r.deadlocks
		fences, restarts, resent, interrupts, crashes = fences+r.fences, restarts+r.restarts, resent+r.resent, interrupts+r.interrupts, crashes+r.crashes
		parked, floored, all = parked+r.parked, floored+r.floored, all+1
		if r.parked > 0 {
			parkedSeeds++
		}
	}
	seeds.Run(t, 1, 50, run)
	t.Logf("%d grants, %d of them blocking and %d flocks, %d EDEADLK, %d fences, %d restarts (%d before a state write) resending %d requests, %d interrupts, %d adopted unlocks parked for a table listing the incarnation (on %d of %d seeds), %d adopted releases floored",
		grants, blocked, flocks, deadlocks, fences, restarts, crashes, resent, interrupts, parked, parkedSeeds, all, floored)
	if seeds.Default() && (grants < 1000 || blocked < 250 || flocks < 250 || fences < 50 || restarts < 50 || crashes < 50 || resent < 25 || interrupts < 50) {
		t.Fatal("the run's faults came too seldom")
	}
	// About one seed in twenty draws an EDEADLK; a deadlock's own answer is TestBlockingLocksInACycleAnswerEDEADLK's.
	if !seeds.Meet(t, 51, 300, func() bool { return deadlocks >= 1 }, run) {
		t.Fatal("no seed drew an EDEADLK")
	}
}

// Each planted bug breaks its invariant: a key taken from a fenced session before its fence is acknowledged, a lock granted over a
// conflicting owner of the node, whole or by range, a successor that adopts no lock, a mount that keeps no lock of a session it left, and a
// successor's release of its predecessor's lock raising the floor to its node's acknowledged version, not waiting for a table listing its
// incarnation, or not at all. The bugs that show in fewer than 1 seed in 20 have scripted tests:
// TestTheLastCloseOfAFlocksFileFreesItsKey, TestAKeyADowngradeLeftExclusiveIsLoweredOnceTheTableComes and TestAKeyNamingNoDaemonIsFreedByALateUnlock.
func TestPlantedLockBugsFailTheLockRun(t *testing.T) {
	for i, c := range []struct {
		p      plants
		inv    string
		seeds  int
		ranged bool
	}{
		{plants{lockUnacked: true}, invLockOrder, seeds.For(45, 150), false},
		{plants{lockLocal: true}, invLockHolder, seeds.For(130, 150), false},
		{plants{lockLocal: true}, invLockHolder, seeds.For(128, 150), true},
		{plants{locksDropped: true}, invLockHolder, seeds.For(47, 150), false},
		{plants{leftForgotten: true}, invLeftLock, seeds.For(145, 150), false},
		{plants{releaseFloorEarly: true}, invLockFloor, seeds.For(135, 150), false},
		{plants{releaseFloorLost: true}, invLockFloor, seeds.For(131, 150), false},
		{plants{downgradeFloorLost: true}, invLockFloor, seeds.For(25, 150), false},
	} {
		if !seeds.Catch(t, nil, 1, c.seeds, func(seed uint64) (bool, error) {
			r := newLockRun(t, seed, c.p)
			if c.ranged {
				r.ranges = rand.New(rand.NewPCG(sim.Salted(seed), 0x5a9e))
			}
			r.inv.Only(c.inv)
			err := r.runLocks()
			return err != nil && strings.Contains(err.Error(), c.inv), nil
		}) {
			t.Errorf("plant %d: no seed broke %q", i, c.inv)
		}
	}
}

// The lock run's heal finds an owner's request whose answer it lost still open, though the owner
// went on: a hang that leaves no lock held passes every other check. The drop is Calls' own
// bookkeeping, so this proves the registry, not the run: a reply the harness really loses leaves
// its owner pending, and heal fails it as never going quiet first.
func TestADroppedAnswerFailsTheLockRun(t *testing.T) {
	r := newMixedLockRun(t, 1)
	r.calls.Drop = 3
	if err := r.runLocks(); err == nil || !strings.Contains(err.Error(), "unanswered") {
		t.Fatalf("the run with its third answer dropped ends %v; want an unanswered call", err)
	}
}

// The lock run's found seeds, kept as sweep inputs: each must keep the run's invariants. The
// scripted tests named in phase-6-testing.md's found-seeds item are their bugs' regression tests.
func TestTheLockRunsFoundSeeds(t *testing.T) {
	for _, seed := range []uint64{173, 413, 834} {
		if err := newLockRun(t, seed, plants{}).runLocks(); err != nil {
			t.Errorf("seed %d: %v", seed, err)
		}
	}
	for _, seed := range []uint64{24407, 1650, 2851} {
		if err := newMixedLockRun(t, seed).runLocks(); err != nil {
			t.Errorf("mixed seed %d: %v", seed, err)
		}
	}
}

// TestALockRunsStateOutlivesNoSeed checks a seed's meta state is garbage once its run ends.
func TestALockRunsStateOutlivesNoSeed(t *testing.T) {
	var states []weak.Pointer[meta.State]
	for seed := range uint64(3) {
		r := newMixedLockRun(t, seed+1)
		if err := r.runLocks(); err != nil {
			t.Fatalf("seed %d: %v", seed+1, err)
		}
		states = append(states, weak.Make(r.nodes[0].h.s))
	}
	runtime.GC()
	for i, s := range states {
		if s.Value() != nil {
			t.Fatalf("seed %d's meta state is still reachable after its run ended", i+1)
		}
	}
}
