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

// invFree counts from the node's last grant where another of its processes takes an older attribute
// answer meanwhile, which makes the kernel discard the read's own (docs/design/cache-coherence.md).
const invFree = "a read under the lock returns what the other node wrote under no lock and committed before, or a write that landed later"

const (
	handOnRounds = 10
	handOnSteps  = 20_000
	handOnRec    = 64
	// handOnFree is where the word both nodes write under no lock starts, on the counter's page.
	handOnFree = 40
)

// handOnRun is two nodes of two processes each, taking turns under the lock of one file, all by fcntl or
// all by flock: each reads the counter at the file's start and writes it one higher, and appends a
// record, then lets go by an unlock, whole or in parts, a downgrade or a close, so one often lets go
// while another of its node takes the lock; a flock's holder may write once more after its close,
// through a mapping, which keeps the flock. One look in four under the lock is an fstat's and a
// mapping's, the others a read()'s, and a holder that wrote may set the mtime back. In half the flock
// seeds most looks are a mapping's, the first node mostly reads, and the second sets dates a few ns apart,
// ahead of every clock and long before one the first node's kernel was shown. Every read, Txn and chunk
// write is answered in random order, with no fault, but half the Txns are slow, landing after ones sent
// later, and so are half the chunk writes' answers. In half the seeds a process of the first node also
// writes the file under no lock, and in half the nodes buffer writes. In half, too, a process of each
// node writes one word of the counter's page under no lock, and the lock's holders read it.
type handOnRun struct {
	t     *testing.T
	rng   *rand.Rand
	flock bool
	// date is the first of the dates the second node sets, 0 when a holder sets the mtime it found.
	date  int64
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
	// free are the values of the word written under no lock, by value, stored the one the disks hold,
	// lands how many landed there, and freed the holders' reads that had to find one of the other node.
	free          []freeWord
	stored, lands uint64
	freed         int
}

// freeWord is a value written under no lock: its node, when it landed among all of them, 0 before,
// and whether a call that commits it returned.
type freeWord struct {
	by        *handOnNode
	landed    uint64
	committed bool
}

// handOnNode is a node, and what its kernel keeps of the file's first page, which it drops when
// the attributes it fetches show another mtime or size.
type handOnNode struct {
	h *mount
	// closing is set while the node lets go of a lock for a close.
	closing bool
	// due is the step each slow Txn in flight waits for, by token.
	due map[uint64]core.Tick
	// landed is the step each chunk write in flight that landed is answered at, by token.
	landed map[uint64]core.Tick
	page   bool
	val    uint64
	mtime  int64
	size   uint64
	// version is the kernel's fi->attr_version, moved by each attribute answer it takes and by an
	// inval_inode (fuse_reverse_inval_inode, fs/fuse/inode.c:404 in Linux 5.15, 531 in 6.12): it discards
	// an answer to a request sent before it last moved (fuse_change_attributes, inode.c:228, 327), but
	// takes a SETATTR's always (fuse_do_setattr). A write moves it too, not here: a write under no lock
	// may then hide the last holder's from a read (docs/design/cache-coherence.md).
	version int
	// dropped is the floor of the word written under no lock when the node's last inval_inode came.
	dropped uint64
	// free is the page's word written under no lock, wrote and raised the last of it and of the counter
	// that the node wrote, and drops counts the page's drops, one of which takes a page a READ in
	// flight then fills.
	free, wrote, raised uint64
	drops               int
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
	r := &handOnRun{t: t, rng: rand.New(rand.NewPCG(sim.Salted(seed), 0x4a0d)), flock: seed%2 == 0, ids: 100, free: make([]freeWord, 1)}
	a := newMount(t, Config{})
	ino, fh := a.create(meta.RootInode, "f")
	a.ok(a.write(ino, fh, 0, make([]byte, handOnRec)))
	a.ok(a.sync(fuseproto.OpFlush, ino, fh))
	a.ok(a.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
	b := otherNode(a)
	b.lookup(meta.RootInode, "f")
	r.ino = ino
	if r.flock && seed/16%2 == 0 {
		r.date = a.now + 3600e9
		b.ok(b.send(touchTo(ino, r.date+60e9)))
		a.mtime(ino)
	}
	for _, h := range []*mount{a, b} {
		h.held, h.m.plant = true, p
		if seed/2%2 == 0 {
			h.m.cfg.Grants, h.m.cfg.WriteBack = granted(0, 16), 1<<20
		}
		n := &handOnNode{h: h, due: map[uint64]core.Tick{}, landed: map[uint64]core.Tick{}}
		r.nodes = append(r.nodes, n)
		for range 2 {
			r.start(n, r.locked)
		}
	}
	if seed/4%2 == 0 {
		r.start(r.nodes[0], r.unlocked)
	}
	if seed/8%2 == 0 {
		for _, n := range r.nodes {
			r.start(n, r.freely)
		}
	}
	return r
}

// chunk answers the i-th chunk call n holds, a write some time after it lands, so that another node's
// may land over it before.
func (r *handOnRun) chunk(n *handOnNode, i int, step core.Tick) {
	h, c := n.h, n.h.chunks[i]
	if !c.Read {
		b, end := h.data[uint64(c.File.Inode)], int(c.Off)+len(c.Data)
		if n.landed[c.Token] == 0 {
			n.landed[c.Token] = step + core.Tick(r.rng.IntN(2)*r.rng.IntN(200))
			b = append(b, make([]byte, max(end-len(b), 0))...)
			copy(b[c.Off:], c.Data)
			h.data[uint64(c.File.Inode)] = b
			return
		}
		delete(n.landed, c.Token)
		c.Data = bytes.Clone(b[c.Off:end])
	}
	h.chunks = slices.Delete(h.chunks, i, i+1)
	h.answerChunk(c)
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

// freely writes the word both nodes write, and syncs it, reads it back or goes on.
func (r *handOnRun) freely(p *handOnProc, ask func(fuseproto.Request) []byte) {
	n, fh := p.n, r.open(ask)
	commit := func(q fuseproto.Request) {
		id := n.wrote
		ask(q)
		r.free[id].committed = true
	}
	for range 3 * handOnRounds {
		id := uint64(len(r.free))
		r.free = append(r.free, freeWord{by: n})
		n.free, n.wrote = id, id
		ask(fuseproto.Request{Opcode: fuseproto.OpWrite, Fh: fh, Offset: handOnFree, Size: 8, Data: le.AppendUint64(nil, id)})
		switch r.rng.IntN(4) {
		case 0:
			commit(fuseproto.Request{Opcode: fuseproto.OpFsync, Fh: fh})
		case 1, 2:
			r.look(n, fh, false, ask)
		}
	}
	commit(fuseproto.Request{Opcode: fuseproto.OpFlush, Fh: fh, LockOwner: 1})
	ask(fuseproto.Request{Opcode: fuseproto.OpRelease, Fh: fh})
}

// look has a process read the size and the first page, from its kernel's while the attributes leave
// it, and returns the size, the counter, the word written under no lock, and whether the page is no
// older than the look: its attributes were taken, or its READ sent. A read()'s request for the
// attributes names its handle (fuse_cache_read_iter, Linux 6.12); an fstat's before a mapping, which asks for none
// of its own, does not.
func (r *handOnRun) look(n *handOnNode, fh uint64, mapped bool, ask func(fuseproto.Request) []byte) (size, val, free uint64, fresh bool) {
	q := fuseproto.Request{Opcode: fuseproto.OpGetattr, Fh: fh, OpFlags: fuseproto.GetattrFh}
	if mapped {
		q.Fh, q.OpFlags = 0, 0
	}
	version := n.version
	_, _, a, err := fuseproto.DecodeAttrOut(ask(q))
	if err != nil {
		r.t.Fatal(err)
	}
	fresh = n.version == version || !n.page
	if n.version == version {
		n.version++
		if m := int64(a.Mtime)*1e9 + int64(a.MtimeNsec); m != n.mtime || a.Size != n.size {
			n.page, n.mtime, n.size, n.drops = false, m, a.Size, n.drops+1
		}
	}
	if n.page {
		return a.Size, n.val, n.free, fresh
	}
	drops, wrote, raised := n.drops, n.wrote, n.raised
	b := ask(fuseproto.Request{Opcode: fuseproto.OpRead, Fh: fh, Size: handOnRec})
	val, free = le.Uint64(b), le.Uint64(b[handOnFree:])
	// The kernel holds the page locked across the READ, so a write since came after it.
	if n.wrote != wrote {
		free = n.wrote
	}
	if n.raised != raised {
		val = n.raised
	}
	if n.drops == drops {
		n.page, n.val, n.free = true, val, free
	}
	return a.Size, val, free, fresh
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
		reads := r.date != 0 && p.n == r.nodes[0]
		shared := r.rng.IntN(4) == 0 != reads
		if shared {
			lock(fuseproto.LockRead, 0, wholeFile)
			r.check(p.n, fh, ask)
		}
		if !shared || r.flock && !reads {
			lock(fuseproto.LockWrite, 0, wholeFile)
			size, was := r.check(p.n, fh, ask), p.n.mtime
			r.count(p.n, fh, ask)
			if r.rng.IntN(2) == 0 {
				r.ids++
				id := r.ids
				ask(fuseproto.Request{Opcode: fuseproto.OpWrite, Fh: fh, Offset: size, Size: handOnRec, Data: words(id, 0, handOnRec), Flags: openAppend})
				r.recs = append(r.recs, id)
			}
			if r.rng.IntN(4) == 0 {
				ask(fuseproto.Request{Opcode: fuseproto.OpFsync, Fh: fh})
			} else if r.date != 0 && p.n == r.nodes[1] && r.rng.IntN(4) != 0 {
				r.touch(p.n, r.date+int64(r.rng.IntN(4)), ask)
			} else if r.date == 0 && r.rng.IntN(3) == 0 && (r.flock || r.rng.IntN(16) == 0) {
				// Seldom by fcntl: it commits the write, which hides carriesOnce.
				r.touch(p.n, was, ask)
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
			r.close(p.n, fh, owner, mapped, ask)
			p.n.page, fh = p.n.page && !mapped, 0
		}
	}
	if fh != 0 {
		r.close(p.n, fh, owner, false, ask)
	}
}

// touch sets the mtime to was, as touch -r does after a write, which hides the write from a kernel
// that holds was. The node's own keeps its pages as it takes the answer (fuse_do_setattr).
func (r *handOnRun) touch(n *handOnNode, was int64, ask func(fuseproto.Request) []byte) {
	_, _, a, err := fuseproto.DecodeAttrOut(ask(touchTo(r.ino, was)))
	if err != nil {
		r.t.Fatal(err)
	}
	n.mtime, n.size, n.version = int64(a.Mtime)*1e9+int64(a.MtimeNsec), a.Size, n.version+1
}

// count raises the counter.
func (r *handOnRun) count(n *handOnNode, fh uint64, ask func(fuseproto.Request) []byte) {
	n.val, n.raised = r.val+1, r.val+1
	ask(fuseproto.Request{Opcode: fuseproto.OpWrite, Fh: fh, Size: 8, Data: le.AppendUint64(nil, r.val+1)})
	r.val++
}

func (r *handOnRun) close(n *handOnNode, fh, owner uint64, mapped bool, ask func(fuseproto.Request) []byte) {
	if !r.flock {
		ask(fuseproto.Request{Opcode: fuseproto.OpFlush, Fh: fh, LockOwner: owner})
		ask(fuseproto.Request{Opcode: fuseproto.OpRelease, Fh: fh})
		return
	}
	ask(fuseproto.Request{Opcode: fuseproto.OpFlush, Fh: fh, LockOwner: 1})
	if mapped {
		// A mapping keeps the flock past the close, and its pages reach the daemon as it ends.
		r.count(n, fh, ask)
	}
	ask(fuseproto.Request{Opcode: fuseproto.OpRelease, Fh: fh, LockOwner: owner, OpFlags: fuseproto.ReleaseFlockUnlock})
}

// floor is where the newest word the other node than n wrote landed whose commit returned.
func (r *handOnRun) floor(n *handOnNode) uint64 {
	var floor uint64
	for _, f := range r.free {
		if f.committed && f.by != n {
			floor = max(floor, f.landed)
		}
	}
	return floor
}

// check has a holder of the lock read the size, the first page and the last record, and returns the
// size. The word written under no lock is no older on the disks than one of the other node whose
// commit returned before, or is one of its own node that has not landed.
func (r *handOnRun) check(n *handOnNode, fh uint64, ask func(fuseproto.Request) []byte) uint64 {
	floor := r.floor(n)
	size, val, free, fresh := r.look(n, fh, r.rng.IntN(4) == 0 || r.date != 0 && r.rng.IntN(8) != 0, ask)
	if want := uint64(handOnRec * (1 + len(r.recs))); size != want {
		r.fail("%s: a holder on session %d sees %d bytes, not the %d the last holders left", invHandOn, n.h.m.cfg.Session, size, want)
	}
	if val != r.val {
		r.fail("%s: a holder on session %d reads the counter %d, not the %d the last holder left", invHandOn, n.h.m.cfg.Session, val, r.val)
	}
	if !fresh {
		floor = n.dropped
	}
	if f := r.free[free]; f.landed < floor && (f.by != n || f.landed != 0) {
		r.fail("%s: a holder on session %d reads write %d, which landed as number %d, and the other node committed number %d before", invFree, n.h.m.cfg.Session, free, f.landed, floor)
	}
	if floor > 0 {
		r.freed++
	}
	if k := len(r.recs); k > 0 {
		if got, want := ask(fuseproto.Request{Opcode: fuseproto.OpRead, Fh: fh, Offset: size - handOnRec, Size: handOnRec}), words(r.recs[k-1], 0, handOnRec); !bytes.Equal(got, want) {
			r.fail("%s: a holder on session %d reads the last record %x, not %x", invHandOn, n.h.m.cfg.Session, got, want)
		}
	}
	return size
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
				if step < n.landed[h.chunks[i].Token] {
					continue
				}
				acts = append(acts, func() { r.chunk(n, i, step) })
			}
		}
		if len(acts) == 0 && slices.ContainsFunc(r.nodes, func(n *handOnNode) bool { return len(n.h.sent)+len(n.h.chunks) > 0 }) {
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
		if v := le.Uint64(r.nodes[0].h.data[r.ino][handOnFree:]); v != r.stored {
			r.lands++
			r.stored, r.free[v].landed = v, r.lands
		}
		for _, n := range r.nodes {
			chunks, sent := len(n.h.chunks), len(n.h.sent)
			n.h.serve()
			if n.h.invalidated(r.ino) {
				n.version, n.dropped = n.version+1, r.floor(n)
				n.h.replies = slices.DeleteFunc(n.h.replies, func(b []byte) bool { return le.Uint64(b[8:]) == 0 })
			}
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
	var beside, writes, freed int
	seeds.Run(t, 1, 200, func(seed uint64) {
		r := newHandOnRun(t, seed, plants{})
		if err := r.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		beside, writes, freed = beside+r.beside, writes+int(r.val), freed+r.freed
	})
	t.Logf("%d writes under the lock, %d locks granted beside a close's release, %d reads of the other node's write under none", writes, beside, freed)
	if seeds.Default() && (writes < 5000 || beside < 800 || freed < 1000) {
		t.Fatal("the run granted locks beside a close's release, or read the other node's writes, too seldom")
	}
}

// Planted, a release that commits once, however long that takes, frees the key without the
// writes another process of its node let go of meanwhile: about one odd seed in 25 finds it, by
// fcntl. Few even ones do, by flock, whose close commits before it lets go: that is
// TestAReleaseCarriesTheWritesUnlockedWhileItCommitted's.
func TestAReleaseCommittingOnceFailsTheHandOnRun(t *testing.T) {
	n := seeds.For(62, 1500)
	if !seeds.Catch(t, nil, 10, n, func(half uint64) (bool, error) {
		return breaks(newHandOnRun(t, 2*half+1, plants{carriesOnce: true}).run(), invHandOn)
	}) {
		t.Error("no odd seed lost a write")
	}
}

// Planted, a daemon that answers a READ from the bytes of its flush in flight leaves its kernel a word
// the other node's has replaced on the disks, under the other's mtime, for the lock's next holder.
func TestAReadServedFromAFlushInFlightFailsTheHandOnRun(t *testing.T) {
	if !seeds.Catch(t, nil, 0, seeds.For(71, 1500), func(n uint64) (bool, error) {
		return breaks(newHandOnRun(t, 16*(n/2)+n%2, plants{readFromBuffer: true}).run(), invFree)
	}) {
		t.Error("no seed read an old word under the lock")
	}
}
