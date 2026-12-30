package fsclient

import (
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
	"go.etcd.io/raft/v3"
)

var (
	orderStates  = flag.Int("orders.states", 3000, "states each setup of TestLocksHoldInEveryOrderOfAFewSteps goes through")
	orderAnswers = flag.Bool("orders.answers", false, "each setup of TestLocksHoldInEveryOrderOfAFewSteps takes every answer the store gives, which costs it depth, and not only those that ask for it")
	orderReplay  = flag.String("orders.replay", "", "the setup and the steps a failure of the orders of locks printed, to log each state of it")
)

// lockCall is a call in hand of process p of node a, on one byte, or a close, on closeByte.
type lockCall struct {
	r    fuseproto.Request
	p    int
	at   uint64
	mode byte // 0 an unlock
	was  byte // what the process held of the byte, which others may be refused for until the call is answered
	amb  bool // another call of the process on the byte was in hand beside it, so its answer does not say what the process holds
	free bool // nobody held or asked for anything that conflicts since it was sent
	own  bool // the process holds what it asks for
}

const closeByte = 99

// lockWorld is node a's mount, whose every read and change of the store waits for a step, node b's, and what each process was told.
//
// Its steps: "10:X0w" has thread 0 of process 1 ask for byte 0 exclusive, waiting (S shared, U an unlock, C a close); "i:10" interrupts
// that call; r and p answer the first read and the first polled one; t applies the first change, e and m apply it and answer that the
// group halted or that it is malformed, n and M the same with nothing applied; d and D drop the answer, the change applied or not, so
// that it goes again; f fails the first read; R restarts the daemon, L brings the table that lists it, l
// lands a change the dead daemon left; bS, bX and bU are node b's lock of the whole file.
type lockWorld struct {
	lockSetup
	a, b   *mount
	ino    uint64
	fhs    map[int]uint64
	bfh    uint64
	held   map[int]map[uint64]byte // by process, byte and mode
	bheld  byte
	pend   []lockCall
	seen   int
	late   []TxnSend
	landed map[string]string  // the lock keys a dead daemon's late changes put, and their values
	failed map[[2]uint64]bool // a process's byte whose call failed or was ambiguous: who holds it is not said
	listed bool
	left   bool
	// settleLost is whether a settle's read failed, which ends it with the key as it is, by design.
	settleLost bool
	bad        string

	nrestarts, nerrs, nops, nbops, nints int
}

// lockSetup is what the orders of a few steps start from and draw their steps from.
type lockSetup struct {
	name  string
	flock bool
	start []string         // done first, one at a time
	prog  map[int][]string // what each thread, ten times its process and its number, asks for
	// How many calls, failed changes, restarts and signals an order has at most, and b's steps.
	ops, errs, restarts, ints int
	bsteps                    string
	wrote, restarted          bool // the file was written to; the daemon has restarted and no table lists it
	answers                   bool // every answer the store gives, not only "e", "m" and "n"
	plant                     plants
}

func (w *lockWorld) fail(f string, a ...any) {
	if w.bad == "" {
		w.bad = fmt.Sprintf(f, a...)
	}
}

func newLockWorld(t *testing.T, c lockSetup) *lockWorld {
	a := newMountOn(t, Config{}, sim.NewPool(1<<20, 1<<16))
	a.m.plant = c.plant
	w := &lockWorld{lockSetup: c, a: a, fhs: map[int]uint64{}, held: map[int]map[uint64]byte{1: {}, 2: {}, 3: {}}, failed: map[[2]uint64]bool{}, landed: map[string]string{}}
	ino, fh := a.create(meta.RootInode, "f")
	w.ino, w.fhs[1] = ino, fh
	w.fhs[2], w.fhs[3] = a.open(ino).Fh, a.open(ino).Fh
	w.b = otherNode(a)
	w.bfh = w.b.open(ino).Fh
	a.replies = nil
	for _, s := range c.start {
		w.act(s)
		a.settle()
		w.replies()
	}
	if c.wrote {
		a.write(ino, w.fhs[1], 0, []byte("x"))
		a.replies = nil
		w.seen = 0
	}
	a.held = true
	if c.restarted {
		w.act("R")
		a.settle()
		w.replies()
		w.nrestarts = 0
	}
	w.nops, w.nbops = 0, 0
	return w
}

func (w *lockWorld) restart() {
	a := w.a
	hs, ls := a.m.Handles(nil), a.m.Locks(nil)
	w.late = append(w.late, a.sent...)
	a.reads, a.sent = nil, nil
	old := a.m
	a.m = New(old.cfg)
	a.m.left, a.m.plant = meta.SessionLease, w.plant
	w.nrestarts++
	inc := max(old.inc, 1) + 1
	a.m.nextFh, a.m.lockVal, a.m.inc = inc<<40, []byte{byte(inc)}, inc
	a.m.SetSessions(&chunkstore.SessionTable{Version: inc - 1, Acked: inc - 1, Next: 10, Live: []uint64{7, 8}, Incs: []uint64{inc - 1, 1}})
	w.listed = false
	a.m.adopt(hs, &a.out)
	a.m.adoptLocks(ls, &a.out)
	a.serve()
	for _, q := range slices.Clone(w.pend) {
		a.resend(q.r)
	}
}

func (w *lockWorld) list() {
	a, inc := w.a, w.a.m.inc
	a.m.SetSessions(&chunkstore.SessionTable{Version: inc, Acked: inc, Next: 10, Live: []uint64{7, 8}, Incs: []uint64{inc, 1}})
	if a.m.incWait && a.m.incAt != 0 {
		a.m.incListed(&a.out)
	}
	w.listed = true
	a.serve()
}

func (w *lockWorld) need() (m byte) {
	for _, h := range w.held {
		for _, x := range h {
			m = max(m, x)
		}
	}
	return m
}

func (w *lockWorld) conflicted(p int, by uint64, mode byte) bool {
	for q, h := range w.held {
		if q != p && conflicts(h[by], mode) {
			return true
		}
	}
	for _, r := range w.pend {
		if r.p != p && r.at == by && (r.mode == 0 || conflicts(r.mode, mode) || conflicts(r.was, mode) || w.flock) {
			return true
		}
	}
	for k := range w.failed {
		if k[0] != uint64(p) && k[1] == by {
			return true
		}
	}
	return w.bheld != 0
}

// act does one step: a letter, or a process's request "p:op".
func (w *lockWorld) act(s string) {
	a := w.a
	switch s {
	case "r", "p":
		i := slices.IndexFunc(a.reads, func(rd Read) bool { return rd.Poll == (s == "p") })
		rd := a.reads[i]
		a.reads = slices.Delete(a.reads, i, i+1)
		a.answerRead(rd)
		a.serve()
	case "f":
		i := slices.IndexFunc(a.reads, func(rd Read) bool { return !rd.Poll })
		rd := a.reads[i]
		a.reads = slices.Delete(a.reads, i, i+1)
		w.settleLost = w.settleLost || a.m.waits[rd.Token].o.req.LockOwner == 0
		w.nerrs++
		a.m.ReadFailed(&a.ctx, rd.Token, &a.out)
		a.serve()
	case "t":
		x := a.sent[0]
		a.sent = slices.Delete(a.sent, 0, 1)
		a.answerTxn(x)
		a.serve()
	case "e", "m", "M", "n", "d", "D":
		x := a.sent[0]
		a.sent = slices.Delete(a.sent, 0, 1)
		if s != "n" && s != "D" && s != "M" {
			var r meta.Result
			if err := a.s.Apply(x.Txn, &r); err != nil {
				a.t.Fatal(err)
			}
		}
		err := meta.ErrHalted
		if s == "m" || s == "M" {
			err = meta.ErrMalformed
		} else if s == "d" || s == "D" {
			err = raft.ErrProposalDropped
		}
		a.m.TxnDone(&a.ctx, x.Token, nil, err, &a.out)
		w.nerrs++
		a.serve()
	case "l":
		var r meta.Result
		err := a.s.Apply(w.late[0].Txn, &r)
		if errors.Is(err, meta.ErrForgotten) { // the successor heard this request's answer
			w.late = w.late[1:]
			break
		} else if err != nil {
			a.t.Fatal(err)
		}
		for _, op := range w.late[0].Txn.Ops {
			if r.FailedCheck == -1 && op.Kind == meta.OpPut {
				w.landed[string(op.Key)] = string(op.Value)
			}
		}
		w.late = w.late[1:]
	case "R":
		w.restart()
	case "L":
		w.list()
	case "bS", "bX", "bU":
		w.nbops++
		typ, m := uint32(fuseproto.LockRead), byte(meta.LockShared)
		if s == "bX" {
			typ, m = fuseproto.LockWrite, meta.LockExclusive
		} else if s == "bU" {
			typ, m = fuseproto.LockUnlock, 0
		}
		if errno := polled(w.b, w.b.send(lk(fuseproto.OpSetlk, w.ino, w.bfh, 9, 0, wholeFile, typ, w.flock))); errno == 0 {
			w.bheld = m
			for i := range w.pend {
				w.pend[i].free = w.pend[i].free && m == 0
			}
		} else if s == "bX" && w.flock && errno == int32(EAGAIN) {
			w.bheld = 0 // Linux drops a flock before it converts it
		} else if s != "bX" || errno != int32(EAGAIN) {
			if s == "bU" {
				w.fail("b's unlock answers %d", errno)
			}
		}
	default:
		if strings.HasPrefix(s, "i:") {
			var th int
			fmt.Sscanf(s, "i:%d", &th)
			i := slices.IndexFunc(w.pend, func(q lockCall) bool { return q.p*10+int(q.r.Lock.PID) == th })
			w.nints++
			a.send(fuseproto.Request{Opcode: fuseproto.OpInterrupt, Interrupted: w.pend[i].r.Unique})
			break
		}
		var th int
		var op string
		fmt.Sscanf(s, "%d:%s", &th, &op)
		w.nops++
		w.request(th, op)
	}
	w.replies()
	w.check()
}

func (w *lockWorld) request(th int, op string) {
	a, p := w.a, th/10
	if op == "C" { // the process closes the file
		clear(w.held[p])
		for b := range uint64(2) {
			delete(w.failed, [2]uint64{uint64(p), b})
		}
		var u uint64
		if w.flock {
			u = a.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: w.ino, Fh: w.fhs[p], LockOwner: uint64(p), OpFlags: fuseproto.ReleaseFlockUnlock})
		} else {
			u = a.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: w.ino, Fh: w.fhs[p], LockOwner: uint64(p)})
		}
		for i := range w.pend {
			// A call held out by another until after the close returned is given its lock after it.
			q := &w.pend[i]
			out := answered(a, u) && !w.flock && !answered(a, q.r.Unique) && !answered(a, q.r.Unique|fuseproto.UniqueResend) && conflicts(w.bheld, q.mode)
			for o, h := range w.held {
				out = out || answered(a, u) && !w.flock && !answered(a, q.r.Unique) && !answered(a, q.r.Unique|fuseproto.UniqueResend) && o != p && conflicts(h[q.at], q.mode)
			}
			q.amb = q.amb || q.p == p && !out
		}
		if !answered(a, u) {
			w.pend = append(w.pend, lockCall{p: p, r: fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: w.ino, Fh: w.fhs[p], LockOwner: uint64(p), Unique: u, Lock: fuseproto.Lock{PID: uint32(th % 10)}}, at: closeByte})
		}
		return
	}
	by := uint64(op[1] - '0')
	oc := fuseproto.OpSetlk
	if strings.HasSuffix(op, "w") {
		oc = fuseproto.OpSetlkw
	}
	var typ uint32
	var mode byte
	switch op[0] {
	case 'S':
		typ, mode = fuseproto.LockRead, meta.LockShared
	case 'X':
		typ, mode = fuseproto.LockWrite, meta.LockExclusive
	case 'U':
		typ = fuseproto.LockUnlock
	}
	r := lk(oc, w.ino, w.fhs[p], uint64(p), by, by, typ, w.flock)
	if w.flock {
		r.Lock.Start, r.Lock.End = 0, wholeFile
	}
	r.Lock.PID = uint32(th % 10)
	q := lockCall{p: p, at: by, mode: mode, was: w.held[p][by], own: mode != 0 && w.held[p][by] >= mode}
	if mode == 0 {
		delete(w.held[p], by)
	} else if w.flock && w.held[p][by] < mode {
		delete(w.held[p], by) // Linux drops it before it converts it
	} else if w.held[p][by] > mode {
		w.held[p][by] = mode
	}
	for i := range w.pend {
		if o := &w.pend[i]; o.p == p && o.at == by && mode != o.mode {
			o.amb, q.amb = true, true
		} else if o.p != p && o.at == by && conflicts(o.mode, mode) {
			o.free = false
		}
	}
	q.amb = q.amb || slices.ContainsFunc(w.pend, func(o lockCall) bool { return o.p == p && o.at == closeByte }) // A close not answered may still let go after it.
	q.free = !w.conflicted(p, by, mode)
	a.unique += 2
	r.Unique = a.unique
	q.r = r
	w.pend = append(w.pend, q)
	a.now++
	a.m.Request(&a.ctx, a.now, &r, &a.out)
	a.serve()
}

func (w *lockWorld) replies() {
	a := w.a
	for ; w.seen < len(a.replies); w.seen++ {
		b := a.replies[w.seen]
		u := le.Uint64(b[8:])
		if u == 0 {
			continue
		}
		i := slices.IndexFunc(w.pend, func(q lockCall) bool { return q.r.Unique == u&^fuseproto.UniqueResend })
		if i < 0 {
			continue
		}
		q := w.pend[i]
		w.pend = slices.Delete(w.pend, i, i+1)
		errno := -int32(le.Uint32(b[4:]))
		switch {
		case q.at == closeByte:
		case errno == int32(EIO):
			w.failed[[2]uint64{uint64(q.p), q.at}] = true
		case errno == 0 && q.amb:
			w.failed[[2]uint64{uint64(q.p), q.at}] = true
		case errno == 0 && q.mode != 0:
			for p, h := range w.held {
				if p != q.p && conflicts(h[q.at], q.mode) {
					w.fail("process %d is given byte %d mode %d beside process %d's %d", q.p, q.at, q.mode, p, h[q.at])
				}
			}
			if conflicts(w.bheld, q.mode) {
				w.fail("process %d is given mode %d beside the other node's %d", q.p, q.mode, w.bheld)
			}
			w.held[q.p][q.at] = q.mode
		case errno == int32(EAGAIN) && q.own && !q.amb:
			w.fail("process %d is refused byte %d mode %d it holds", q.p, q.at, q.mode)
		case errno == int32(EAGAIN) && q.free && !q.amb:
			w.fail("process %d is refused byte %d mode %d nobody holds", q.p, q.at, q.mode)
		}
	}
}

// stored is the mode of node a's key in the store.
func (w *lockWorld) stored() (k byte) {
	for _, x := range lockKeys(w.a, w.ino) {
		if x.Session == 7 && (x.Mode&meta.LockFlock != 0) == w.flock {
			k = max(k, x.Mode&^meta.LockFlock)
		}
	}
	return k
}

func (w *lockWorld) check() {
	if w.left {
		return
	}
	for _, fl := range w.a.m.locks {
		for _, o := range fl.owners {
			if !fl.unsure && !fl.closing(o.id) && o.mode() > w.stored() {
				w.fail("the mount has process %d hold mode %d under a key of mode %d", o.id, o.mode(), w.stored())
			}
		}
	}
	if n := w.need(); n != 0 {
		if k := w.stored(); k < n {
			w.fail("the processes hold mode %d under a key of mode %d", n, k)
		}
		for p, h := range w.held {
			for by, m := range h {
				var kind byte
				if w.flock {
					kind = meta.LockFlock
				}
				fl, ok := w.a.m.fileLocks(w.ino, kind, false), false
				if fl != nil {
					if i := fl.owner(uint64(p)); i >= 0 && !fl.closing(uint64(p)) {
						for _, r := range fl.owners[i].ranges {
							ok = ok || r.start <= by && by <= r.end && r.mode >= m
						}
					}
				}
				if !ok {
					w.fail("process %d holds byte %d mode %d, which the mount forgot", p, by, m)
				}
			}
		}
	}
}

// ends brings every call to its end, every process letting go, and wants nothing left.
func (w *lockWorld) ends() {
	a := w.a
	for len(w.late) > 0 {
		w.act("l")
	}
	if !w.listed && (w.restarted || w.nrestarts > 0) {
		w.act("L")
	}
	quiet := func() {
		for range 12 {
			a.settle()
			w.replies()
			w.check()
			if !a.pollOnce() {
				break
			}
			w.replies()
			w.check()
		}
	}
	quiet()
	for _, q := range w.pend {
		held := false
		for p, h := range w.held {
			held = held || p != q.p && conflicts(h[q.at], q.mode)
		}
		// Two that wait for each other may both wait: one of them waits on a lock an ambiguous call took.
		if !held && w.bheld == 0 && q.r.Opcode != fuseproto.OpSetlkw {
			w.fail("%v of process %d byte %d is never answered", q.r.Opcode, q.p, q.at)
		}
	}
	if w.bheld != 0 {
		w.act("bU")
	}
	for range 4 {
		for p := 1; p <= 3; p++ {
			w.request(p*10+9, "C")
			quiet()
		}
	}
	for _, q := range w.pend {
		w.fail("at the end %v of process %d byte %d is not answered", q.r.Opcode, q.p, q.at)
	}
	if len(a.m.locks) != 0 && (w.settleLost || errors.Is(a.m.locks[0].refused, meta.ErrMalformed)) {
		// Such a settle ends for good, by design: the file's next lock and unlock free the key.
		w.request(19, "X0w")
		quiet()
		w.request(19, "C")
		quiet()
	}
	if len(a.m.locks) != 0 {
		w.fail("the mount remembers %+v", *a.m.locks[0])
	}
	if a.m.Pending() != 0 {
		w.fail("%d calls in hand at the end", a.m.Pending())
	}
	if ks := sessionKeys(a, w.ino); len(ks) != 0 && !w.deadDaemonsKey() {
		w.fail("keys %+v at the end", ks)
	} else if len(ks) != 0 {
		return
	}
	w.bheld = 0
	w.act("bX")
	if w.bheld != meta.LockExclusive {
		w.fail("the other node is refused at the end")
	}
}

// deadDaemonsKey reports whether each key the session left is one that a dead daemon's change put after its successor had read the
// keys: "Locks survive a daemon restart" in docs/design/cache-coherence.md says why it may stay until the session ends.
func (w *lockWorld) deadDaemonsKey() bool {
	from, to := w.a.m.bound(nil, w.ino, meta.InodeLock), w.a.m.bound(nil, w.ino, meta.InodeLock+1)
	return !slices.ContainsFunc(w.a.scanNow(Read{Start: from, End: to, Limit: 100}), func(kv meta.KV) bool {
		var k meta.Key
		if err := meta.DecodeKey(kv.Key, &k); err != nil {
			w.a.t.Fatal(err)
		}
		v, ok := w.landed[string(kv.Key)]
		return k.Session == w.a.m.cfg.Session && !(ok && v == string(kv.Value) && v != string(w.a.m.lockVal))
	})
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// leave has the session end: each lock a process was told it has is kept as left.
func (w *lockWorld) leave() {
	w.left = true
	held := map[int]map[uint64]byte{}
	for p, h := range w.held {
		held[p] = map[uint64]byte{}
		for b, m := range h {
			held[p][b] = m
		}
	}
	w.a.m.SetSession(9, &w.a.out)
	w.a.serve()
	for p, h := range held {
		for by, m := range h {
			if !slices.ContainsFunc(w.a.m.leftLocks, func(l Lock) bool {
				return l.Owner == uint64(p) && l.Start <= by && by <= l.End && l.Mode&^meta.LockFlock >= m
			}) {
				w.fail("the session ends and the lock of process %d, byte %d mode %d, is not left: %+v", p, by, m, w.a.m.leftLocks)
			}
		}
	}
	w.a.settle()
	for range 8 {
		w.a.pollOnce()
	}
	for _, o := range w.a.m.ops {
		if locking(o) {
			w.fail("the session ended and %v of owner %d waits on", o.req.Opcode, o.req.LockOwner)
		}
	}
}

// unmounts has the kernel's connection go, with calls in hand: the mount ends them, and frees its keys.
func (w *lockWorld) unmounts() {
	w.left = true
	a := w.a
	a.connectionGone()
	a.settle()
	if !w.listed && (w.restarted || w.nrestarts > 0) {
		w.list()
	}
	for range 12 {
		a.settle()
		a.pollOnce()
	}
	if n := a.m.Pending(); n != 0 {
		w.fail("%d calls in hand after the unmount", n)
	}
	if ks := sessionKeys(a, w.ino); len(ks) != 0 && !w.settleLost && !w.deadDaemonsKey() && (len(a.m.locks) == 0 || !errors.Is(a.m.locks[0].refused, meta.ErrMalformed)) {
		w.fail("keys %+v after the unmount", ks)
	}
}

func (w *lockWorld) next() (as []string) {
	a := w.a
	if slices.ContainsFunc(a.reads, func(rd Read) bool { return !rd.Poll }) {
		as = append(as, "r")
		if w.answers && w.nerrs < w.errs {
			as = append(as, "f")
		}
	}
	if slices.ContainsFunc(a.reads, func(rd Read) bool { return rd.Poll }) {
		as = append(as, "p")
	}
	if len(a.sent) > 0 {
		as = append(as, "t")
		if w.nerrs < w.errs {
			as = append(as, "e", "m", "n")
			if w.answers {
				as = append(as, "M", "d", "D")
			}
		}
	}
	if len(w.late) > 0 {
		as = append(as, "l")
	}
	if w.nrestarts < w.restarts {
		as = append(as, "R")
	}
	if !w.listed && (w.restarted || w.nrestarts > 0) {
		as = append(as, "L")
	}
	if w.nbops < len(w.bsteps) {
		as = append(as, "b"+w.bsteps[w.nbops:w.nbops+1])
	}
	ths := make([]int, 0, 4)
	for th := range w.prog {
		ths = append(ths, th)
	}
	slices.Sort(ths)
	for _, th := range ths {
		if slices.ContainsFunc(w.pend, func(q lockCall) bool { return q.p*10+int(q.r.Lock.PID) == th }) {
			if w.nints < w.ints {
				as = append(as, fmt.Sprintf("i:%d", th))
			}
			continue
		}
		if w.nops < w.ops {
			for _, op := range w.prog[th] {
				as = append(as, fmt.Sprintf("%d:%s", th, op))
			}
		}
	}
	return as
}

func (w *lockWorld) key() string {
	var b strings.Builder
	a := w.a
	ids := map[*op]int{}
	for i, o := range a.m.ops {
		ids[o] = i
		fmt.Fprintf(&b, "o%d:%v/%d/%d/%d/%d/%d.%d/%v%v%v%v%v/%d/%d/%d|", i, o.req.Opcode, o.req.LockOwner, btoi(o.req.Unique != 0), o.req.Lock.PID, o.req.Lock.Type, o.step, o.lmode, o.dropped, o.again, o.intr, o.ended, o.retrying, o.carried, o.pending, o.req.Lock.Start)
	}
	for _, fl := range a.m.locks {
		busy, rel := -1, -1
		if fl.busy != nil {
			busy = ids[fl.busy]
		}
		if fl.releasing != nil {
			rel = ids[fl.releasing]
		}
		fmt.Fprintf(&b, "f%d:%+v/%d/%v%v/%d/%d/%d/", fl.kind, fl.owners, fl.key, fl.unsure, fl.adopted, busy, rel, fl.turn)
		for _, p := range fl.waiting {
			fmt.Fprintf(&b, "%d,", ids[p])
		}
	}
	for _, rd := range a.reads {
		fmt.Fprintf(&b, "R%v%d", rd.Poll, ids[a.m.waits[rd.Token].o])
	}
	for _, s := range a.sent {
		fmt.Fprintf(&b, "T%+v", s.Txn.Ops)
	}
	for _, s := range w.late {
		fmt.Fprintf(&b, "Z%+v", s.Txn.Ops)
	}
	from, to := a.m.bound(nil, w.ino, meta.InodeLock), a.m.bound(nil, w.ino, meta.InodeLock+1)
	fmt.Fprintf(&b, "K%x", a.scanNow(Read{Start: from, End: to, Limit: 100}))
	fmt.Fprintf(&b, "H%v/%d/", w.held, w.bheld)
	for _, q := range w.pend {
		fmt.Fprintf(&b, "%d/%d/%d/%d/%v%v%v/%d,", q.p, q.at, q.mode, q.was, q.amb, q.free, q.own, q.r.Lock.PID)
	}
	fmt.Fprintf(&b, "%v%q", w.failed, w.landed)
	fmt.Fprintf(&b, "B%v%d/%d/%d/%d/%d/%v/%v%v%d", w.settleLost, w.nrestarts, w.nerrs, w.nops, w.nbops, w.nints, w.listed, a.m.incWait, a.m.incAt, a.m.lockVal)
	return b.String()
}

func lockSetups() []lockSetup {
	small := map[int][]string{10: {"X0", "U0"}, 20: {"C", "S1w"}, 30: {"X1"}}
	return []lockSetup{
		{name: "resent", answers: true, start: []string{"20:S0"}, prog: map[int][]string{10: {"S0", "X0"}, 20: {"X0w"}, 21: {"C"}}, ops: 3, errs: 1, bsteps: "SUX"},
		{name: "resentrestart", answers: true, start: []string{"20:S0", "10:S1"}, prog: map[int][]string{10: {"X1w", "C"}, 20: {"X0w", "S0w"}, 21: {"C", "U0"}}, ops: 4, errs: 2, restarts: 1, ints: 1, bsteps: "SUX"},
		{name: "younger", start: []string{"20:S1", "10:S0"}, restarted: true, prog: map[int][]string{10: {"C"}, 20: {"X0w", "X1w", "X1"}, 21: {"C"}, 22: {"S0"}, 30: {"X1"}}, ops: 4, errs: 1, bsteps: "SUX"},
		{name: "youngerwrote", start: []string{"10:X0", "20:S1"}, wrote: true, prog: map[int][]string{10: {"C", "U0"}, 20: {"X0w", "S0w"}, 21: {"C"}, 30: {"X0"}}, ops: 4, errs: 0, bsteps: "SUX"},
		{name: "issue", start: []string{"10:S0", "20:S1"}, restarted: true, prog: map[int][]string{10: {"X0", "U0"}, 20: {"C", "S1w", "X1"}, 30: {"X1"}}, ops: 4, errs: 1, bsteps: "X"},
		{name: "excl", start: []string{"10:X0", "20:S1"}, prog: small, ops: 4, errs: 1, restarts: 1, bsteps: "SX"},
		{name: "twice", start: []string{"10:X0", "20:S1"}, prog: map[int][]string{10: {"U0"}, 20: {"C", "S1"}}, ops: 3, errs: 1, restarts: 2, bsteps: "SX"},
		{name: "onebyte", start: []string{"10:S0", "20:S0"}, restarted: true, prog: map[int][]string{10: {"X0w", "S0", "U0"}, 20: {"C", "S0w", "X0"}}, ops: 4, errs: 1, bsteps: "SX"},
		{name: "threads", start: []string{"10:X0", "20:X1"}, restarted: true, prog: map[int][]string{20: {"C", "S1", "X1w"}, 21: {"S1", "U1"}, 10: {"U0"}}, ops: 4, errs: 1, bsteps: "S"},
		{name: "signals", start: []string{"10:S0", "20:S1"}, restarted: true, prog: map[int][]string{10: {"X0"}, 20: {"C", "S1w"}, 30: {"X1w"}}, ops: 4, errs: 1, ints: 2, bsteps: "S"},
		{name: "flock", flock: true, start: []string{"10:S0", "20:S0"}, restarted: true, prog: map[int][]string{10: {"X0", "S0", "U0"}, 20: {"U0", "S0w", "X0"}, 21: {"U0", "S0"}}, ops: 4, errs: 1, bsteps: "SX"},
		{name: "flockexcl", flock: true, start: []string{"10:X0"}, prog: map[int][]string{10: {"X0w", "S0", "U0"}, 20: {"S0w", "X0"}}, ops: 3, errs: 1, restarts: 1, bsteps: "SX"},
		{name: "deadlock", start: []string{"10:X0", "20:X1"}, restarted: true, prog: map[int][]string{10: {"X1w", "U0", "C"}, 20: {"X0w", "U1", "C"}}, ops: 4, errs: 1, ints: 1, bsteps: "S"},
		{name: "wrote", start: []string{"10:X0", "20:S1"}, wrote: true, restarted: true, prog: map[int][]string{10: {"U0", "S0", "C"}, 20: {"C", "S1w", "X1"}}, ops: 4, errs: 1, bsteps: "SX"},
	}
}

// lockSteps does steps from c's start, up to the first that breaks a rule.
func lockSteps(t *testing.T, c lockSetup, steps []string) *lockWorld {
	w := newLockWorld(t, c)
	for i := 0; i < len(steps) && w.bad == ""; i++ {
		w.act(steps[i])
	}
	return w
}

// lockOrders goes through the orders of c's steps breadth first, up to max states and leaving out what follows a state met before. At
// each it has every call end and every process let go, and has the session end instead. It returns the states, how many steps
// deep they lie, how many orders it left and the first that breaks a rule.
func lockOrders(t *testing.T, c lockSetup, max int) (states, deep, left int, bad string) {
	seen := map[string]bool{}
	todo := [][]string{nil}
	for ; len(todo) > 0 && states < max; todo = todo[1:] {
		steps := todo[0]
		w := lockSteps(t, c, steps)
		broken := func(w *lockWorld, how string) bool {
			if w.bad != "" {
				bad = fmt.Sprintf("%s; %s: %s", w.bad, how, orderReplayOf(c, steps))
			}
			return bad != ""
		}
		if broken(w, "at the last step") {
			return
		}
		k := w.key()
		if seen[k] {
			continue
		}
		seen[k] = true
		states, deep = states+1, len(steps)
		for _, s := range w.next() {
			todo = append(todo, append(slices.Clone(steps), s))
		}
		if w.ends(); broken(w, "once every process let go") {
			return
		}
		w = lockSteps(t, c, steps)
		if w.leave(); broken(w, "once the session ended") {
			return
		}
		w = lockSteps(t, c, steps)
		if w.unmounts(); broken(w, "once unmounted") {
			return
		}
	}
	return states, deep, len(todo), ""
}

func orderReplayOf(c lockSetup, steps []string) string {
	return fmt.Sprintf("replay with -run TestLocksHoldInEveryOrderOfAFewSteps -orders.replay %q", c.name+" "+strings.Join(steps, " "))
}

// In every order of a few steps, no two processes are told that they hold locks which exclude each other, the store's key covers what
// they hold, a lock nobody excludes is not refused, every call ends once the table comes, nothing is left once every process let go,
// and the session's end leaves each lock a process relies on. scripts/seeds.sh runs longer orders, drawn.
func TestLocksHoldInEveryOrderOfAFewSteps(t *testing.T) {
	if *orderReplay != "" {
		showLockOrder(t, strings.Fields(*orderReplay))
		return
	}
	for _, c := range lockSetups() {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			c.answers = c.answers || *orderAnswers
			states, deep, left, bad := lockOrders(t, c, *orderStates)
			if bad != "" {
				t.Error(bad)
			}
			t.Logf("%d states up to %d steps deep, %d orders left", states, deep, left)
		})
	}
}

// Longer orders than TestLocksHoldInEveryOrderOfAFewSteps goes through, drawn, with more calls and faults to each.
func TestLocksHoldInRandomOrders(t *testing.T) {
	setups := lockSetups()
	seeds.Run(t, 1, 300, func(seed uint64) {
		if bad := lockWalk(t, setups[seed%uint64(len(setups))], seed); bad != "" {
			t.Fatalf("seed %d: %s", seed, bad)
		}
	})
}

func lockWalk(t *testing.T, c lockSetup, seed uint64) string {
	rng := rand.New(rand.NewPCG(sim.Salted(seed), 0x10c4))
	c.ops, c.errs, c.restarts, c.ints, c.bsteps, c.answers = c.ops+3, c.errs+1, c.restarts+1, c.ints+1, c.bsteps+"US", true
	w := newLockWorld(t, c)
	var steps []string
	for n := 1 + rng.IntN(24); n > 0 && w.bad == ""; n-- {
		as := w.next()
		if len(as) == 0 {
			break
		}
		steps = append(steps, as[rng.IntN(len(as))])
		w.act(steps[len(steps)-1])
	}
	how := "at the last step"
	if k := rng.IntN(8); w.bad == "" && k < 2 {
		how = "once the session ended"
		w.leave()
	} else if w.bad == "" && k == 2 {
		how = "once unmounted"
		w.unmounts()
	} else if w.bad == "" {
		how = "once every process let go"
		w.ends()
	}
	if w.bad == "" {
		return ""
	}
	return fmt.Sprintf("%s; %s of %s: %s", w.bad, how, c.name, strings.Join(steps, " "))
}

// The orders see a bug: with a lock answered from memory while its key is unsure, one of a few steps breaks a rule.
func TestAPlantedLockBugBreaksAnOrderOfAFewSteps(t *testing.T) {
	for _, c := range lockSetups() {
		if c.name != "excl" {
			continue
		}
		c.plant.unsureTrusted = true
		if _, _, _, bad := lockOrders(t, c, *orderStates); bad == "" {
			t.Error("no order breaks")
		} else {
			t.Log(bad)
		}
	}
}

func showLockOrder(t *testing.T, line []string) {
	setups := lockSetups()
	i := slices.IndexFunc(setups, func(c lockSetup) bool { return c.name == line[0] })
	if i < 0 {
		t.Fatalf("no setup %q", line[0])
	}
	w := newLockWorld(t, setups[i])
	t.Logf("start %s", w.key())
	for _, s := range line[1:] {
		w.act(s)
		t.Logf("%s: %s bad %q", s, w.key(), w.bad)
	}
	v := lockSteps(t, setups[i], line[1:])
	w.ends()
	v.leave()
	t.Logf("once every process let go: %s", w.key())
	if w.bad != "" || v.bad != "" {
		t.Errorf("%q, or once the session ended %q", w.bad, v.bad)
	}
}
