package fsclient

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// belowMinLive answers ev, a write or punch of the file r.short names, as the primary of a
// placement group with fewer than min_live members up does: refused, to be sent again.
func (r *fsRun) belowMinLive(ctx *core.Context, ev *core.Event) (core.Action, bool) {
	if r.short == 0 || ev.Kind != core.EvNetRecv {
		return core.Action{}, false
	}
	frame, data := chunkstore.Frame(ctx.Pool, &ev.Msg)
	var u chunkstore.Update
	if kind, err := chunkstore.Peek(frame); err != nil || kind != chunkstore.KindWrite && kind != chunkstore.KindPunch ||
		chunkstore.DecodeUpdate(frame, data, &u) != nil || uint64(u.Chunk.Inode) != r.short {
		return core.Action{}, false
	}
	if ev.Msg.Buf != core.NoBuf {
		ctx.Pool.Free(ev.Msg.Buf)
	}
	a := core.Action{Kind: core.ActNetSend, Peer: ev.Peer, Reply: true}
	rp := chunkstore.Response{Kind: chunkstore.KindReply, ID: u.ID, Status: chunkstore.StatusRefused, Epoch: runTable().Epoch, Interval: 1}
	if err := chunkstore.Attach(ctx.Pool, &a.Msg, chunkstore.AppendResponse(nil, &rp), core.NoBuf); err != nil {
		panic(err)
	}
	return a, true
}

// stuckRun is the truncate run with no fault and no process of its own, stepped by the test.
type stuckRun struct {
	*fsRun
	evicted int
}

func newStuckRun(t *testing.T, writeBack bool) *stuckRun {
	return stuckRunOf(newTruncRun(t, 920000, plants{}), writeBack)
}

func stuckRunOf(of *fsRun, writeBack bool) *stuckRun {
	r := &stuckRun{fsRun: of}
	r.writeBack = writeBack
	r.until("the mounts' setup", func() bool {
		return r.s.Time() >= runFor && r.ds[1] != nil && r.ds[0].ready && r.ds[1].ready && r.files[0].ino != 0 && r.files[1].ino != 0
	})
	if writeBack {
		for _, d := range r.ds {
			d.g.SetGrants(granted(1, meta.WritebackBuffer), 8<<20)
		}
	}
	for _, m := range r.reps {
		m.sv.Recall = meta.RecallTimeout
	}
	return r
}

func (r *stuckRun) step() {
	now := r.s.Time()
	for _, d := range r.ds {
		if d == nil {
			continue
		}
		for _, pr := range d.procs {
			pr.failed = true
		}
		if d.fenceLapse && d.n.Up() && (d.n.Paused() || !d.h.Valid(leaseGrantor, leaseAt(d.n.Clock().Read(now)))) {
			r.version++
			d.live, d.fenceLapse, d.lapseFenced = 0, false, true
			r.evicted++
		}
		if d.takeAt != 0 && now >= d.takeAt && d.n.Up() {
			r.take(d)
		}
	}
	r.settle()
	for a := range r.nodes() {
		for b := range r.nodes() {
			r.s.Heal(a, b)
		}
	}
	cs := r.s.Choices()
	r.s.Take(cs[r.rng.Below(uint64(len(cs)))])
	r.tend()
}

func (r *stuckRun) until(what string, done func() bool) {
	r.t.Helper()
	for from := r.s.Time(); !done(); r.step() {
		if r.s.Time() > from+2*runFor {
			r.t.Fatalf("%s took over %d", what, 2*runFor)
		}
	}
}

func (r *stuckRun) later(d core.Tick) {
	to := r.s.Time() + d
	r.until("a wait", func() bool { return r.s.Time() >= to })
}

// start has process i of daemon k make the call f makes.
func (r *stuckRun) start(k, i int, f func(p *sim.Process)) *sim.Process {
	d := r.ds[k]
	p := d.procs[i].p
	d.n.Call(d.loop, func(ctx *core.Context, acts []core.Action) []core.Action { return d.pass(ctx, acts, func() { f(p) }) })
	return p
}

// call is start, waiting for the call's end, which it wants without an error.
func (r *stuckRun) call(k, i int, f func(p *sim.Process)) *sim.Process {
	r.t.Helper()
	p := r.start(k, i, f)
	r.until("a call", func() bool { return !p.Busy() })
	if p.Errno != 0 {
		r.t.Fatalf("a call of daemon %d failed with errno %d", k, p.Errno)
	}
	return p
}

func (r *stuckRun) purging(ino uint64) bool {
	s := r.current()
	if s == nil {
		return true
	}
	_, _, pending, _ := r.look(s, ino)
	return pending
}

// nodeA and nodeB are the daemons of the tests' node A, on a storage node, and node B, on a node
// with no replica of the shard.
const nodeA, nodeB = 1, 0

// opened is the run with node A and node B each holding file F open, B another file too, with
// 8 KiB of F and 4 KiB of the other written and synced by B.
func (r *stuckRun) opened() (f, other runFile) {
	r.t.Helper()
	f, other = r.files[0], r.files[1]
	r.call(nodeA, 0, func(p *sim.Process) { p.Open(f.name, 2) })
	for i, file := range []runFile{f, other} {
		r.call(nodeB, i, func(p *sim.Process) { p.Open(file.name, 2) })
		r.call(nodeB, i, func(p *sim.Process) { p.Write(0, words(1, 0, 8192-4096*i)) })
		r.call(nodeB, i, func(p *sim.Process) { p.Fsync() })
	}
	return f, other
}

// errno is the errno process i of daemon k's call f ends with.
func (r *stuckRun) errno(k, i int, f func(p *sim.Process)) int32 {
	r.t.Helper()
	p := r.start(k, i, f)
	r.until("a call", func() bool { return !p.Busy() })
	return p.Errno
}

// A truncate evicts no node for a flush that waits on the disks: node B has bytes of file F to
// send, or a write or an fsync of them in hand, and another file open; F's placement group goes
// below min_live; node A truncates F. Past recall_timeout B keeps its session, and once the
// disks are back the purge ends, B's other file reads and syncs, and what B wrote of F below the
// cut is there.
func TestATruncateEvictsNoNodeWhoseFlushWaitsForDisks(t *testing.T) {
	for _, c := range []struct {
		name             string
		writeBack, fsync bool
	}{{"bytes buffered", true, false}, {"an fsync waiting", true, true}, {"a write in flight", false, false}} {
		t.Run(c.name, func(t *testing.T) {
			r := newStuckRun(t, c.writeBack)
			f, _ := r.opened()
			session := r.ds[nodeB].session
			r.short = f.ino
			b := r.start(nodeB, 0, func(p *sim.Process) { p.Write(0, words(2, 0, 8192)) })
			if c.writeBack {
				r.until("the buffered write", func() bool { return !b.Busy() })
			}
			if c.fsync {
				r.start(nodeB, 0, func(p *sim.Process) { p.Fsync() })
			}
			r.later(meta.ReclaimGap)
			r.call(nodeA, 0, func(p *sim.Process) { p.Truncate(4096) })
			r.later(meta.RecallTimeout + 2*meta.SessionLease)
			if !r.purging(f.ino) {
				t.Error("the purge ended with node B's writes still to land")
			}
			r.short = 0
			r.until("B's call and the purge", func() bool { return !b.Busy() && !r.purging(f.ino) })
			if r.evicted != 0 || r.ds[nodeB].session != session {
				t.Errorf("node B was evicted %d times, its session %d now %d", r.evicted, session, r.ds[nodeB].session)
			}
			if b.Errno != 0 {
				t.Errorf("node B's call on the truncated file failed with errno %d", b.Errno)
			}
			if e := r.errno(nodeB, 0, func(p *sim.Process) { p.Fsync() }); e != 0 {
				t.Errorf("node B's fsync of the truncated file failed with errno %d", e)
			}
			if e := r.errno(nodeB, 1, func(p *sim.Process) { p.Read(0, 4096) }); e != 0 {
				t.Errorf("a read of node B's other file failed with errno %d", e)
			}
			if e := r.errno(nodeB, 1, func(p *sim.Process) { p.Fsync() }); e != 0 {
				t.Errorf("an fsync of node B's other file failed with errno %d", e)
			}
			r.call(nodeA, 1, func(p *sim.Process) { p.Open(f.name, 0) })
			if got := r.call(nodeA, 1, func(p *sim.Process) { p.Read(0, 8192) }).Data; !bytes.Equal(got, words(2, 0, 4096)) {
				t.Errorf("node A reads %d bytes of the truncated file, not the 4096 node B wrote below the cut", len(got))
			}
		})
	}
}

// A node that stops with a file open is evicted all the same, about recall_timeout after the owner
// last heard of it: after the truncate when it said nothing, and after its last word when it had
// said for a while that its writes wait for disks. Its session's end ends the purge's wait.
func TestATruncateStillEvictsAStoppedNode(t *testing.T) {
	for _, spoke := range []core.Tick{0, meta.RecallTimeout * 2 / 3} {
		r := newStuckRun(t, true)
		f, _ := r.opened()
		r.call(nodeB, 0, func(p *sim.Process) { p.Write(0, words(2, 0, 8192)) })
		stop := func() { r.s.Pause(r.ds[nodeB].n.ID(), pauseStops[0], 3*meta.RecallTimeout, false) }
		if spoke == 0 {
			stop()
		}
		r.short = f.ino
		r.call(nodeA, 0, func(p *sim.Process) { p.Truncate(4096) })
		if spoke != 0 {
			r.later(spoke)
			stop()
		}
		r.short = 0
		from := r.s.Time()
		r.until("the purge", func() bool { return !r.purging(f.ino) })
		if took := r.s.Time() - from; r.evicted != 1 || took < meta.RecallTimeout*2/3 || took > meta.RecallTimeout*3/2 {
			t.Errorf("after %d of words, the purge ended %d after the node stopped, with it evicted %d times, want recall_timeout and once", spoke, took, r.evicted)
		}
	}
}

// A mount asked again for a drain that waits for its writes says so, once an ask, and starts no
// second drain; an owner of an older release refuses the word, which changes nothing. One that
// waits for anything else, a Txn or a request lost in the machine, says nothing, so that its
// owner evicts it, though an application goes on overwriting the file, its WRITEs landing: with the
// word said for those (neg-word-wedged) the wait never ends.
func TestAMountSaysItsDrainGoesOnOnlyWhileAWriteIsInFlight(t *testing.T) {
	for _, c := range []struct {
		name          string
		cfg           Config
		wedged        bool
		p             plants
		words, drains int
	}{
		{"a write in flight", Config{}, false, plants{}, 2, 1},
		{"a flush in flight", Config{Grants: granted(0, 2), WriteBack: 1 << 20}, false, plants{}, 2, 1},
		{"a release's commit in flight", Config{Grants: granted(0, 2), WriteBack: 1 << 20}, false, plants{}, 2, 1},
		{"a request lost", Config{}, true, plants{}, 0, 0},
		{"a Txn in flight", Config{}, false, plants{}, 0, 1},
		{"planted: silent", Config{}, false, plants{silentFlush: true}, 0, 1},
		{"planted: a request lost", Config{}, true, plants{wordWedged: true}, 2, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newMount(t, c.cfg)
			h.m.plant = c.p
			ino, fh := h.create(meta.RootInode, "f")
			h.held = true
			if c.wedged {
				h.m.nodes[ino].busy = h.m.newOp()
				h.write(ino, fh, 0, []byte("overwritten"))
				if len(h.chunks) != 1 {
					t.Fatalf("%d chunk writes in flight, want the application's", len(h.chunks))
				}
			} else if c.name == "a Txn in flight" {
				h.write(ino, fh, core.ChunkSize, []byte("behind its raise"))
			} else {
				h.write(ino, fh, 0, []byte("in flight"))
			}
			if c.name == "a release's commit in flight" {
				h.sync(fuseproto.OpRelease, ino, fh)
				if len(h.chunks) != 1 {
					t.Fatalf("%d chunk writes in flight, want the release's", len(h.chunks))
				}
			}
			count := func(reg byte) (n int) {
				for _, rd := range h.regs {
					if rd.Reg == reg && rd.Term == 3 {
						n++
					}
				}
				return n
			}
			for range 3 {
				h.m.Drain(&h.ctx, &meta.DrainAsk{Term: 3, ID: 1, Volume: vol, Inode: ino}, &h.out)
				h.serve()
			}
			if n := count(meta.RegDraining); n != c.words || count(meta.RegDrained) != 0 {
				t.Fatalf("asked three times, the mount said %d times that it drains, want %d, and answered %d times", n, c.words, count(meta.RegDrained))
			}
			for _, rd := range h.reads {
				if rd.Reg == meta.RegDraining {
					h.m.ReadFailed(&h.ctx, rd.Token, &h.out)
				}
			}
			h.held = false
			for _, s := range h.sent {
				h.answerTxn(s)
			}
			for _, w := range h.chunks {
				h.answerChunk(w)
			}
			h.serve()
			if n := count(meta.RegDrained); n != c.drains {
				t.Fatalf("the mount answered %d drains once its writes landed, want %d", n, c.drains)
			}
		})
	}
}

// A mount asked for a second drain of a file while its first waits, after another truncate or by a
// new owner, takes it as an ask of its own: it says the word to each, naming its drain, and answers
// both once the write lands, as an owner counts neither for another drain.
func TestAMountAnswersEveryDrainAskedWhileItsWriteWaits(t *testing.T) {
	h := newMount(t, Config{Grants: granted(0, 2), WriteBack: 1 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	h.write(ino, fh, 0, []byte("buffered"))
	h.held = true
	asks := []meta.DrainAsk{{Term: 3, ID: 1}, {Term: 3, ID: 2}, {Term: 4, ID: 1}}
	for i := range asks {
		asks[i].Volume, asks[i].Inode = vol, ino
		for range 2 {
			h.m.Drain(&h.ctx, &asks[i], &h.out)
			h.serve()
		}
	}
	h.held = false
	for _, c := range h.chunks {
		h.answerChunk(c)
	}
	h.serve()
	for _, a := range asks {
		words, answers := 0, 0
		for _, rd := range h.regs {
			switch {
			case rd.Term != a.Term || rd.Drain != a.ID:
			case rd.Reg == meta.RegDraining:
				words++
			case rd.Reg == meta.RegDrained:
				answers++
			}
		}
		if words != 1 || answers != 1 {
			t.Errorf("drain %d of term %d, asked twice, got %d words and %d answers, want one of each", a.ID, a.Term, words, answers)
		}
	}
}

// A write past a gap that a dead client may have written to reads its chunks first, holding the file: a drain behind it waits as long
// as one of them is in a placement group short of disks, and the mount says so, naming that chunk.
// It says nothing once only the attributes read beside them are out.
func TestAMountSaysItsDrainWaitsForAGapsRead(t *testing.T) {
	h, ino, fh := gapMount(t)
	dead := otherNode(h)
	dfh := dead.open(ino).Fh
	dead.m.nodes[ino].step = maxRaise
	dead.ok(dead.write(ino, dfh, core.ChunkSize, pattern(4096)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}))
	h.held, h.heldLooks, h.regs = true, true, nil
	h.write(ino, fh, 3*core.ChunkSize-8192, pattern(4096))
	for len(h.chunks) == 0 && h.step() {
	}
	if len(h.chunks) != 3 || !h.chunks[0].Read || len(h.reads) != 1 {
		t.Fatalf("the write waits for chunk calls %+v and reads %+v, want its gap's 3 chunks and the attributes", h.chunks, h.reads)
	}
	ask := func() (words []uint32) {
		h.regs = nil
		h.m.Drain(&h.ctx, &meta.DrainAsk{Term: 3, ID: 1, Volume: vol, Inode: ino}, &h.out)
		h.serve()
		for _, rd := range h.regs {
			if rd.Reg == meta.RegDraining {
				words = append(words, rd.Chunk)
			}
		}
		return words
	}
	ask()
	answer := func(but uint64) (left []ChunkCall) {
		for len(h.chunks) > 0 {
			c := h.chunks[0]
			h.chunks = h.chunks[1:]
			if c.Off/core.ChunkSize == but {
				left = append(left, c)
				continue
			}
			h.answerChunk(c)
			h.serve()
		}
		return left
	}
	left := answer(1)
	if got := ask(); len(left) != 1 || !slices.Equal(got, []uint32{1}) {
		t.Fatalf("with chunk 1's read %+v at a disk the mount said its drain waits for %v", left, got)
	}
	h.chunks = left
	answer(3)
	if got := ask(); len(got) != 0 {
		t.Fatalf("with only the attributes' read out the mount said its drain waits for %v", got)
	}
}
