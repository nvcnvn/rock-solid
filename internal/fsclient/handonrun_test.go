package fsclient

import (
	"bytes"
	"errors"
	"fmt"
	"iter"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

const invHandOn = "a read under the lock returns every write made under it before it was let go of"

const (
	handOnRounds = 10
	handOnSteps  = 20_000
	handOnRec    = 64
)

// handOnRun is two nodes of two processes each, taking turns under the lock of one file, all by
// fcntl or all by flock: each reads the counter at the file's start and writes it one higher, and
// appends a record, then lets go by an unlock, whole or in parts, a downgrade or a close, so one
// often lets go while another of its node takes the lock; a flock's holder may write once more
// after its close, through a mapping, which keeps the flock. Every read, Txn and chunk write is
// answered in random order, with no fault, but half the Txns are slow, landing after ones sent
// later. In half the seeds a process of the first node also
// writes the file under no lock, and in half the nodes buffer writes.
type handOnRun struct {
	t     *testing.T
	rng   *rand.Rand
	flock bool
	nodes []*handOnNode
	procs []*handOnProc
	ino   uint64
	calls sim.Calls
	// val and recs are the counter and the records as the lock's holders left them.
	val  uint64
	recs []uint64
	ids  uint64
	err  error
	// beside counts the locks granted while the node let go of another for a close.
	beside int
}

// handOnNode is a node, and what its kernel keeps of the file's first page, which it drops when
// the attributes it fetches show another mtime or size.
type handOnNode struct {
	h *mount
	// closing is set while the node lets go of a lock for a close.
	closing bool
	// due is the step each slow Txn in flight waits for, by token.
	due   map[uint64]core.Tick
	page  bool
	val   uint64
	mtime int64
	size  uint64
}

type handOnProc struct {
	n       *handOnNode
	next    func() (fuseproto.Request, bool)
	stop    func()
	pending uint64
	locking bool
	errno   int32
	body    []byte
	done    bool
}

var errHandOnStopped = errors.New("stopped")

func newHandOnRun(t *testing.T, seed uint64, p plants) *handOnRun {
	r := &handOnRun{t: t, rng: rand.New(rand.NewPCG(sim.Salted(seed), 0x4a0d)), flock: seed%2 == 0, ids: 100}
	a := newMount(t, Config{})
	ino, fh := a.create(meta.RootInode, "f")
	a.ok(a.write(ino, fh, 0, make([]byte, handOnRec)))
	a.ok(a.sync(fuseproto.OpFlush, ino, fh))
	a.ok(a.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
	b := otherNode(a)
	b.lookup(meta.RootInode, "f")
	r.ino = ino
	for _, h := range []*mount{a, b} {
		h.held, h.m.plant = true, p
		if seed/2%2 == 0 {
			h.m.cfg.Grants, h.m.cfg.WriteBack = granted(0, 16), 1<<20
		}
		n := &handOnNode{h: h, due: map[uint64]core.Tick{}}
		r.nodes = append(r.nodes, n)
		for range 2 {
			r.start(n, r.locked)
		}
	}
	if seed/4%2 == 0 {
		r.start(r.nodes[0], r.unlocked)
	}
	return r
}

// start runs body as a process of n, each call of ask one request's.
func (r *handOnRun) start(n *handOnNode, body func(p *handOnProc, ask func(fuseproto.Request) []byte)) {
	p := &handOnProc{n: n}
	p.next, p.stop = iter.Pull(func(yield func(fuseproto.Request) bool) {
		defer func() {
			if e := recover(); e != nil && e != errHandOnStopped {
				panic(e)
			}
		}()
		body(p, func(q fuseproto.Request) []byte {
			q.NodeID = r.ino
			if !yield(q) {
				panic(errHandOnStopped)
			}
			if p.errno != 0 && (p.errno != int32(EAGAIN) || q.Opcode != fuseproto.OpSetlk) {
				r.fail("opcode %d of owner %d failed with errno %d with no fault", q.Opcode, q.LockOwner, p.errno)
			}
			return p.body
		})
	})
	r.procs = append(r.procs, p)
}

func (r *handOnRun) fail(format string, args ...any) {
	if r.err == nil {
		r.err = fmt.Errorf(format, args...)
	}
	panic(errHandOnStopped)
}

func (r *handOnRun) open(ask func(fuseproto.Request) []byte) uint64 {
	o, err := fuseproto.DecodeOpen(ask(fuseproto.Request{Opcode: fuseproto.OpOpen, Flags: 2}))
	if err != nil {
		r.t.Fatal(err)
	}
	return o.Fh
}

// unlocked writes bytes no lock's holder reads, on the counter's page.
func (r *handOnRun) unlocked(_ *handOnProc, ask func(fuseproto.Request) []byte) {
	fh := r.open(ask)
	for i := range uint64(4 * handOnRounds) {
		ask(fuseproto.Request{Opcode: fuseproto.OpWrite, Fh: fh, Offset: handOnRec / 2, Size: 8, Data: words(i, 0, 8)})
	}
	ask(fuseproto.Request{Opcode: fuseproto.OpFlush, Fh: fh, LockOwner: 1})
	ask(fuseproto.Request{Opcode: fuseproto.OpRelease, Fh: fh})
}

func (r *handOnRun) locked(p *handOnProc, ask func(fuseproto.Request) []byte) {
	var fh, owner uint64
	lock := func(typ uint32, start, end uint64) {
		q := lk(fuseproto.OpSetlkw, r.ino, fh, owner, start, end, typ, r.flock)
		if typ != fuseproto.LockUnlock && r.rng.IntN(8) != 0 {
			// One that waits in memory sleeps through a close's release: only one asked during it
			// is granted beside it.
			q.Opcode = fuseproto.OpSetlk
		}
		for ask(q); p.errno != 0; {
			ask(q)
		}
	}
	for range handOnRounds {
		if fh == 0 {
			fh = r.open(ask)
			if owner == 0 || r.flock {
				r.ids++
				owner = r.ids
			}
		}
		shared := r.rng.IntN(4) == 0
		if shared {
			lock(fuseproto.LockRead, 0, wholeFile)
			r.check(p.n, fh, ask)
		}
		if !shared || r.flock {
			lock(fuseproto.LockWrite, 0, wholeFile)
			size := r.check(p.n, fh, ask)
			r.count(fh, ask)
			p.n.val = r.val
			if r.rng.IntN(2) == 0 {
				r.ids++
				id := r.ids
				ask(fuseproto.Request{Opcode: fuseproto.OpWrite, Fh: fh, Offset: size, Size: handOnRec, Data: words(id, 0, handOnRec), Flags: openAppend})
				r.recs = append(r.recs, id)
			}
			if r.rng.IntN(4) == 0 {
				ask(fuseproto.Request{Opcode: fuseproto.OpFsync, Fh: fh})
			}
		}
		switch r.rng.IntN(4) {
		case 0:
			lock(fuseproto.LockUnlock, 0, wholeFile)
		case 1:
			lock(fuseproto.LockRead, 0, wholeFile)
			r.check(p.n, fh, ask)
			if !r.flock {
				lock(fuseproto.LockUnlock, 0, 7)
			}
			lock(fuseproto.LockUnlock, 0, wholeFile)
		default:
			mapped := r.flock && !shared && r.rng.IntN(2) == 0
			r.close(fh, owner, mapped, ask)
			p.n.page, fh = p.n.page && !mapped, 0
		}
	}
	if fh != 0 {
		r.close(fh, owner, false, ask)
	}
}

// count raises the counter.
func (r *handOnRun) count(fh uint64, ask func(fuseproto.Request) []byte) {
	ask(fuseproto.Request{Opcode: fuseproto.OpWrite, Fh: fh, Size: 8, Data: le.AppendUint64(nil, r.val+1)})
	r.val++
}

func (r *handOnRun) close(fh, owner uint64, mapped bool, ask func(fuseproto.Request) []byte) {
	if !r.flock {
		ask(fuseproto.Request{Opcode: fuseproto.OpFlush, Fh: fh, LockOwner: owner})
		ask(fuseproto.Request{Opcode: fuseproto.OpRelease, Fh: fh})
		return
	}
	ask(fuseproto.Request{Opcode: fuseproto.OpFlush, Fh: fh, LockOwner: 1})
	if mapped {
		// A mapping keeps the flock past the close, and its pages reach the daemon as it ends.
		r.count(fh, ask)
	}
	ask(fuseproto.Request{Opcode: fuseproto.OpRelease, Fh: fh, LockOwner: owner, OpFlags: fuseproto.ReleaseFlockUnlock})
}

// check has a holder of the lock read the size, the counter, from its kernel's page while the
// attributes leave it, and the last record, and returns the size.
func (r *handOnRun) check(n *handOnNode, fh uint64, ask func(fuseproto.Request) []byte) uint64 {
	_, _, a, err := fuseproto.DecodeAttrOut(ask(fuseproto.Request{Opcode: fuseproto.OpGetattr}))
	if err != nil {
		r.t.Fatal(err)
	}
	if m := int64(a.Mtime)*1e9 + int64(a.MtimeNsec); m != n.mtime || a.Size != n.size {
		n.page, n.mtime, n.size = false, m, a.Size
	}
	if want := uint64(handOnRec * (1 + len(r.recs))); a.Size != want {
		r.fail("%s: a holder on session %d sees %d bytes, not the %d the last holders left", invHandOn, n.h.m.cfg.Session, a.Size, want)
	}
	if !n.page {
		n.val, n.page = le.Uint64(ask(fuseproto.Request{Opcode: fuseproto.OpRead, Fh: fh, Size: 8})), true
	}
	if n.val != r.val {
		r.fail("%s: a holder on session %d reads the counter %d, not the %d the last holder left", invHandOn, n.h.m.cfg.Session, n.val, r.val)
	}
	if k := len(r.recs); k > 0 {
		if got, want := ask(fuseproto.Request{Opcode: fuseproto.OpRead, Fh: fh, Offset: a.Size - handOnRec, Size: handOnRec}), words(r.recs[k-1], 0, handOnRec); !bytes.Equal(got, want) {
			r.fail("%s: a holder on session %d reads the last record %x, not %x", invHandOn, n.h.m.cfg.Session, got, want)
		}
	}
	return a.Size
}

// run runs every process to its end and returns the first break.
func (r *handOnRun) run() error {
	defer func() {
		for _, p := range r.procs {
			p.stop()
		}
	}()
	for step := core.Tick(1); step <= handOnSteps; step++ {
		var acts []func()
		live := false
		for _, p := range r.procs {
			live = live || !p.done
			if !p.done && p.pending == 0 {
				acts = append(acts, func() { r.ask(p, step) })
			}
		}
		for _, n := range r.nodes {
			h := n.h
			for i := range h.reads {
				acts = append(acts, func() { rd := h.reads[i]; h.reads = slices.Delete(h.reads, i, i+1); h.answerRead(rd) })
			}
			for i := range h.sent {
				if step < n.due[h.sent[i].Token] {
					continue
				}
				acts = append(acts, func() { s := h.sent[i]; h.sent = slices.Delete(h.sent, i, i+1); h.answerTxn(s) })
			}
			for i := range h.chunks {
				acts = append(acts, func() { c := h.chunks[i]; h.chunks = slices.Delete(h.chunks, i, i+1); h.answerChunk(c) })
			}
		}
		if len(acts) == 0 && slices.ContainsFunc(r.nodes, func(n *handOnNode) bool { return len(n.h.sent) > 0 }) {
			continue
		}
		if len(acts) == 0 {
			if live {
				return fmt.Errorf("the run stopped with processes waiting: %v", r.calls.Unanswered(step))
			}
			return r.left()
		}
		for _, n := range r.nodes {
			n.closing = slices.ContainsFunc(n.h.m.ops, func(o *op) bool { return o.req.Unique == 0 && locking(o) && o.req.LockOwner != 0 })
		}
		acts[r.rng.IntN(len(acts))]()
		for _, n := range r.nodes {
			chunks, sent := len(n.h.chunks), len(n.h.sent)
			n.h.serve()
			for i := range n.h.chunks[chunks:] {
				n.h.chunks[chunks+i].Data = bytes.Clone(n.h.chunks[chunks+i].Data)
			}
			for _, s := range n.h.sent[sent:] {
				if r.rng.IntN(2) == 0 {
					n.due[s.Token] = step + core.Tick(r.rng.IntN(200))
				}
			}
		}
		for _, p := range r.procs {
			if p.pending != 0 && p.n.h.replied(p.pending) {
				p.errno, p.body = p.n.h.reply(p.pending)
				p.n.h.replies = slices.DeleteFunc(p.n.h.replies, func(b []byte) bool { return le.Uint64(b[8:]) == p.pending })
				r.calls.Answer(p.pending<<1 | uint64(p.n.h.m.cfg.Session&1))
				p.pending = 0
				if p.locking && p.errno == 0 && p.n.closing {
					r.beside++
				}
			}
		}
		if r.err != nil {
			return r.err
		}
	}
	return fmt.Errorf("not over after %d steps: %v", handOnSteps, r.calls.Unanswered(handOnSteps))
}

func (r *handOnRun) ask(p *handOnProc, step core.Tick) {
	q, more := p.next()
	if !more {
		p.done = true
		return
	}
	h := p.n.h
	h.unique += 2
	h.now++
	q.Unique, p.pending, p.locking = h.unique, h.unique, (q.Opcode == fuseproto.OpSetlkw || q.Opcode == fuseproto.OpSetlk) && q.Lock.Type != fuseproto.LockUnlock
	r.calls.Open(q.Unique<<1|uint64(h.m.cfg.Session&1), fmt.Sprintf("opcode %d", q.Opcode), step)
	h.m.Request(&h.ctx, h.now, &q, &h.out)
}

// left checks the file the processes left: no lock key, and every write.
func (r *handOnRun) left() error {
	h := r.nodes[0].h
	if ks := lockKeys(h, r.ino); len(ks) != 0 {
		return fmt.Errorf("lock keys %+v are left with no process holding a lock", ks)
	}
	b := h.data[r.ino]
	if size := h.attr(r.ino).Size; size != uint64(handOnRec*(1+len(r.recs))) || uint64(len(b)) != size || le.Uint64(b) != r.val {
		return fmt.Errorf("%s: the file ends with %d bytes, %d stored, and the counter %d, want %d records and %d", invHandOn, size, len(b), le.Uint64(b), len(r.recs), r.val)
	}
	for i, id := range r.recs {
		if got := b[handOnRec*(1+i):][:handOnRec]; !bytes.Equal(got, words(id, 0, handOnRec)) {
			return fmt.Errorf("%s: record %d reads %x", invHandOn, i, got)
		}
	}
	return nil
}

// Processes of two nodes reading, raising and appending under one lock find every write made
// under it before, whichever way each lets go and whatever its node does beside.
func TestTheHandOnRunLosesNoWriteUnderTheLock(t *testing.T) {
	var beside, writes int
	seeds.Run(t, 1, 200, func(seed uint64) {
		r := newHandOnRun(t, seed, plants{})
		if err := r.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		beside, writes = beside+r.beside, writes+int(r.val)
	})
	t.Logf("%d writes under the lock, %d locks granted beside a close's release", writes, beside)
	if seeds.Default() && (writes < 5000 || beside < 800) {
		t.Fatal("the run granted locks beside a close's release too seldom")
	}
}

// Planted, a release that commits once, however long that takes, frees the key without the
// writes another process of its node let go of meanwhile: about one odd seed in ten finds it, by
// fcntl, and one even seed in eighty, by flock, whose close commits before it lets go.
func TestAReleaseCommittingOnceFailsTheHandOnRun(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	for _, c := range []struct {
		odd, first uint64
		n          int
	}{{1, 10, seeds.For(100, 1000)}, {0, 84, seeds.For(13, 1000)}} {
		if !seeds.Catch(t, &budget, c.first, c.n, func(half uint64) (bool, error) {
			return breaks(newHandOnRun(t, 2*half+c.odd, plants{carriesOnce: true}).run(), invHandOn)
		}) {
			t.Errorf("seeds of parity %d: none lost a write", c.odd)
		}
	}
}
