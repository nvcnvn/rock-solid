package fsclient

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

const invOldPage = "a read under the lock returns bytes the disks held since the lock was asked for"

// restartRun is node A, whose kernel serves two processes that use a file under no lock and one that
// reads it under the lock, beside node B, which writes the file and sets its mtime. Every metadata read,
// Txn and chunk call takes effect and is answered at two random steps, and A's daemon dies and is
// succeeded at any of them, unless it buffers writes, which a crash may lose.
type restartRun struct {
	t       *testing.T
	rng     *rand.Rand
	k       *sim.Mount
	a, b    *mount
	ino, bh uint64
	calls   []*restartCall
	users   []*sim.Process
	writes  [2]bool
	reader  *sim.Process
	mortal  bool
	down    bool
	id      uint64
	step    int
	saved   int64
	// held is what the disks held at each word of restartWords since the lock was asked for, nil under none.
	held map[int64][][]byte
	// unheard says that A's kernel discarded the first mtime this daemon showed it, and holds last, a predecessor's: the
	// gap "After a daemon restart" in docs/design/fill-window.md leaves.
	unshown, unheard bool
	last             int64

	logging              bool
	log                  []string
	checks, deaths, gaps int
}

type restartCall struct {
	h              *mount
	what           string
	effect, answer func()
	effected       bool
	due            int
}

var (
	restartWords = []int64{0, 8, 4088, 4096, 8184}
	restartSpans = [][2]int64{{0, 8}, {8, 8}, {0, 4096}, {0, 8192}, {4088, 16}, {4096, 4096}, {4096, 8}, {0, 12288}, {8184, 8}}
)

// newRestartRun builds seed's run: A buffers writes in one of four, and B in two of three.
func newRestartRun(t *testing.T, seed uint64, p plants, logging bool) *restartRun {
	r := &restartRun{t: t, rng: rand.New(rand.NewPCG(seed, 77)), id: 100, logging: logging}
	buffers := Config{Grants: granted(0, 64), WriteBack: 1 << 20}
	cfg := Config{}
	if r.mortal = seed%4 != 0; !r.mortal {
		cfg = buffers
	}
	r.a, r.k, r.ino = pagedFileOn(t, cfg, 4)
	r.a.m.plant, r.k.NoGap = p, p.lockKeepsPages
	r.users = []*sim.Process{r.k.Process(1), r.k.Process(2)}
	r.reader = r.k.Process(3)
	r.reader.Open("f", 2)
	r.a.kernel(r.k, -1)
	r.b = otherNode(r.a)
	if seed%3 != 0 {
		r.b.m.cfg.Grants, r.b.m.cfg.WriteBack = buffers.Grants, buffers.WriteBack
	}
	r.b.now += []int64{0, -5e8, 5e8, -1e6, 1e6, 3}[r.rng.IntN(6)]
	r.bh = r.b.open(r.ino).Fh
	r.saved = r.b.attr(r.ino).Mtime
	r.a.held, r.b.held = true, true
	return r
}

func (r *restartRun) say(f string, a ...any) {
	if r.logging {
		r.log = append(r.log, fmt.Sprintf(f, a...))
	}
}

func (r *restartRun) landed() {
	for w, vs := range r.held {
		if v := r.a.data[r.ino][w : w+8]; len(vs) == 0 || !bytes.Equal(vs[len(vs)-1], v) {
			r.held[w] = append(vs, bytes.Clone(v))
		}
	}
}

func (r *restartRun) add(h *mount, what string, effect, answer func()) {
	name := "A "
	if h == r.b {
		name = "B "
	}
	r.calls = append(r.calls, &restartCall{h: h, what: name + what, effect: effect, answer: answer})
}

// collect takes h's calls to run at later steps.
func (r *restartRun) collect(h *mount) {
	for len(h.openers) > 0 {
		ps := h.openers
		h.openers = nil
		for _, p := range ps {
			h.m.OpenerDone(&h.ctx, p.Token, &Creds{Call: CallTruncate}, &h.out)
		}
		h.serve()
	}
	for _, rd := range h.reads {
		if rd.Reg == meta.RegDrained || rd.Poll {
			r.add(h, "drain", func() {}, func() { h.answerRead(rd) })
			continue
		}
		var kvs []meta.KV
		r.add(h, "read", func() {
			for _, kv := range h.scanNow(rd) {
				kvs = append(kvs, meta.KV{Key: bytes.Clone(kv.Key), Value: bytes.Clone(kv.Value)})
			}
		}, func() { h.m.ReadDone(&h.ctx, rd.Token, kvs, &h.out) })
	}
	for _, s := range h.sent {
		var res meta.Result
		r.add(h, "txn", func() {
			if err := h.s.Apply(s.Txn, &res); err != nil {
				r.t.Fatal(err)
			}
		}, func() { h.m.TxnDone(&h.ctx, s.Token, &res, nil, &h.out) })
	}
	for _, c := range h.chunks {
		if c.Read {
			var then []byte
			r.add(h, "chunk read", func() { then = bytes.Clone(h.data[r.ino]) }, func() {
				now := h.data[r.ino]
				h.data[r.ino] = then
				h.answerChunk(c)
				h.data[r.ino] = now
			})
			continue
		}
		data := bytes.Clone(c.Data)
		r.add(h, fmt.Sprintf("chunk write %d+%d", c.Off, len(data)), func() {
			b := h.data[r.ino]
			b = append(b, make([]byte, max(0, int(c.Off)+len(data)-len(b)))...)
			copy(b[c.Off:], data)
			h.data[r.ino] = b
			r.landed()
		}, func() {
			c.Data = bytes.Clone(h.data[r.ino][c.Off:][:len(data)])
			h.answerChunk(c)
		})
	}
	h.reads, h.sent, h.chunks = nil, nil, nil
}

func (r *restartRun) pump() {
	for {
		r.collect(r.b)
		r.b.replies = nil
		if r.down {
			return
		}
		r.a.deliver(r.k)
		r.collect(r.a)
		f, ok := r.k.Read()
		if !ok {
			r.watch()
			return
		}
		r.a.frame(r.k, f)
	}
}

// watch follows whether A's kernel took the first mtime its daemon showed it.
func (r *restartRun) watch() {
	n, now := r.a.m.node(r.ino), r.k.Mtime(r.ino)
	switch {
	case n.top == 0:
		r.unheard = false
	case r.unshown:
		r.unheard = now != n.mtime
	case now != r.last:
		r.unheard = false
	}
	r.unshown, r.last = n.top == 0, now
}

// turn takes one step of a call of h, or of either node's if h is nil, and reports false when there is none.
func (r *restartRun) turn(h *mount) bool {
	r.pump()
	r.step++
	var due, all []int
	for i, c := range r.calls {
		if h == nil || c.h == h {
			if all = append(all, i); c.due <= r.step {
				due = append(due, i)
			}
		}
	}
	if len(all) == 0 {
		return false
	}
	if len(due) == 0 {
		due = all
	}
	i := due[r.rng.IntN(len(due))]
	c := r.calls[i]
	c.h.now += int64(r.rng.IntN(3)) * int64(r.rng.IntN(1000))
	if !c.effected {
		r.say("  %s lands", c.what)
		c.effected = true
		c.effect()
		c.due = r.step + r.rng.IntN(2)*r.rng.IntN(60)
		if r.rng.IntN(2) == 0 || c.due > r.step {
			return true
		}
	}
	r.calls = slices.Delete(r.calls, i, i+1)
	r.say("  %s answered", c.what)
	c.answer()
	c.h.serve()
	r.pump()
	return true
}

// dies ends A's daemon: each of its calls that did not land does now or never, B may go on while it is
// down, and its successor serves what the kernel sends again.
func (r *restartRun) dies() {
	r.say("A's daemon dies")
	r.deaths++
	r.calls = slices.DeleteFunc(r.calls, func(c *restartCall) bool {
		if c.h == r.a && !c.effected && r.rng.IntN(2) == 0 {
			r.say("  %s lands as it dies", c.what)
			c.effect()
		}
		return c.h == r.a
	})
	r.a.chunks, r.a.openers, r.a.replies = nil, nil, nil
	hs, ls, p := r.a.m.Handles(nil), r.a.m.Locks(nil), r.a.m.plant
	r.down = true
	for range r.rng.IntN(2) * r.rng.IntN(40) {
		r.turn(r.b)
	}
	r.down = false
	r.a.successor(hs, ls)
	r.a.m.plant, r.a.m.nextFh = p, 1<<40+uint64(r.deaths)<<24
	if err := r.k.Write(fuseproto.AppendResend(nil)); err != nil {
		r.t.Fatal(err)
	}
	r.pump()
}

func (r *restartRun) word(n int64) []byte {
	r.id++
	b := make([]byte, 0, n)
	for int64(len(b)) < n {
		b = le.AppendUint64(b, r.id)
	}
	return b
}

// writing reports whether a call of A that changes the file has yet to return.
func (r *restartRun) writing() bool {
	for i, p := range r.users {
		if p.Busy() && r.writes[i] {
			return true
		}
	}
	for _, o := range r.a.m.ops {
		switch o.req.Opcode {
		case fuseproto.OpWrite, fuseproto.OpSetattr, fuseproto.OpCopyFileRange, fuseproto.OpCopyFileRange64:
			return true
		}
	}
	return false
}

// time is an mtime to set: one B saved, or a few ns before the last A's daemon showed its kernel.
func (r *restartRun) time() int64 {
	if n := r.a.m.nodes[r.ino]; n != nil && n.mtime > 1e9 && r.rng.IntN(2) == 0 {
		return n.mtime - int64(r.rng.IntN(5))
	}
	return r.saved
}

// act has A's i-th user make a call.
func (r *restartRun) act(i int) {
	p, s, n := r.users[i], restartSpans[r.rng.IntN(len(restartSpans))], r.rng.IntN(20)
	if r.writing() && n < 10 {
		n += 10
	}
	if p.Fh() == 0 {
		r.say("A%d opens", i)
		r.writes[i] = false
		p.Open("f", 2|uint32(r.rng.IntN(4)/3)*0o40000)
		return
	}
	r.say("A%d call %d at %d+%d", i, n, s[0], s[1])
	r.writes[i] = n < 10
	switch n {
	case 0, 1, 2, 3, 4, 5, 6:
		p.Write(s[0], r.word(s[1]))
	case 7:
		p.WriteSynced(s[0]&^4095, r.word(4096), 4096)
	case 8:
		p.CopyRange(8192, 0, 4096)
	case 9:
		if r.rng.IntN(2) == 0 {
			p.Utimes(r.time())
		} else {
			p.Truncate(4 * sim.PageSize)
		}
	case 10:
		p.MapRead(s[0], 8)
	case 11:
		p.Fdatasync()
	case 12:
		p.Stat()
	case 13:
		r.k.DropCache(r.ino)
	case 14:
		p.Fsync()
	case 15:
		p.Close()
	default:
		p.Read(s[0], int(s[1]))
	}
}

// free is one step under no lock.
func (r *restartRun) free() {
	r.a.now += int64(r.rng.IntN(2) * r.rng.IntN(100000))
	r.b.now += int64(r.rng.IntN(2) * r.rng.IntN(100000))
	few := len(r.b.m.ops) < 3
	switch q := r.rng.IntN(10); {
	case r.mortal && r.rng.IntN(25) == 0:
		r.dies()
	case q < 2:
		if i := r.rng.IntN(2); !r.users[i].Busy() {
			r.act(i)
		}
	case q == 2 && few:
		s := restartSpans[r.rng.IntN(len(restartSpans))]
		r.say("B writes %d+%d", s[0], s[1])
		r.b.write(r.ino, r.bh, uint64(s[0]), r.word(s[1]))
	case q == 3 && few && r.rng.IntN(3) == 0:
		at := r.time()
		r.say("B sets mtime %d", at)
		r.b.send(touchTo(r.ino, at))
	case q == 3 && few:
		r.saved = r.b.attr(r.ino).Mtime
		r.say("B syncs")
		r.b.sync(fuseproto.OpFsync, r.ino, r.bh)
	case q == 4 && !r.reader.Busy():
		r.say("R reads")
		r.reader.Read(0, 8200)
	default:
		r.turn(nil)
	}
	r.pump()
}

// until takes steps until done, which every call is to be within a bound.
func (r *restartRun) until(what string, done func() bool) error {
	for n := 0; !done(); n++ {
		if !r.turn(nil) || n > 5000 {
			return fmt.Errorf("stuck at %s", what)
		}
		r.pump()
	}
	return nil
}

func (r *restartRun) idle() bool { return !r.reader.Busy() }

// underLock has B's writes committed and every write of A returned, and then reads the file under the
// lock twice, with calls of A that change nothing beside it.
func (r *restartRun) underLock() error {
	r.say("B's last fsync")
	for len(r.b.m.ops) > 0 && r.turn(r.b) {
	}
	r.b.sync(fuseproto.OpFsync, r.ino, r.bh)
	r.pump()
	if err := r.until("the last writes before the lock", func() bool { return len(r.b.m.ops) == 0 && !r.writing() && r.idle() }); err != nil {
		return err
	}
	for i, p := range r.users {
		if p.Busy() || p.Fh() == 0 || r.rng.IntN(2) == 0 {
			continue
		}
		r.writes[i] = false
		n := r.rng.IntN(5)
		r.say("A%d call %d beside the lock", i, n)
		switch n {
		case 0:
			p.Fsync()
		case 1:
			p.Close()
		case 2:
			p.Read(0, 8200)
		case 3:
			p.Stat()
		case 4:
			r.k.DropCache(r.ino)
		}
	}
	for range r.rng.IntN(4) {
		r.turn(nil)
	}
	if r.mortal && r.rng.IntN(4) == 0 {
		r.dies()
	}
	r.held = map[int64][][]byte{}
	for _, w := range restartWords {
		r.held[w] = nil
	}
	r.landed()
	r.say("R locks")
	r.reader.Lock(true)
	r.pump()
	if err := r.until("the lock", r.idle); err != nil {
		return err
	}
	for range 2 {
		r.say("R reads under the lock")
		r.reader.Read(0, 8200)
		r.pump()
		if err := r.until("the read under the lock", r.idle); err != nil {
			return err
		}
		if r.reader.Errno != 0 || len(r.reader.Data) != 8200 {
			return fmt.Errorf("the read under the lock returned %d bytes, errno %d", len(r.reader.Data), r.reader.Errno)
		}
		if err := r.current(r.reader.Data); err != nil && r.unheard {
			r.gaps++
			return nil
		} else if err != nil {
			return err
		}
		r.checks++
	}
	r.held = nil
	r.say("R unlocks")
	r.reader.Lock(false)
	r.pump()
	return r.until("the unlock", r.idle)
}

// current checks a read of the file's start: each word as the disks held it since the lock was asked for, or as
// A's buffer will leave it.
func (r *restartRun) current(got []byte) error {
	n := r.a.m.node(r.ino)
	for _, w := range restartWords {
		v := got[w : w+8]
		if slices.ContainsFunc(r.held[w], func(h []byte) bool { return bytes.Equal(h, v) }) {
			continue
		}
		if at := uint64(w); slices.ContainsFunc(append(n.sent[:], n.wb), func(b wbuf) bool {
			return b.buf != core.NoBuf && at >= b.base && at < b.hi && bytes.Equal(v, r.a.m.buffers().Bytes(b.buf)[at-b.at:][:8])
		}) {
			continue
		}
		return fmt.Errorf("%s: at %d it read %x, not one of %x", invOldPage, w, v, r.held[w])
	}
	return nil
}

func (r *restartRun) run() error {
	for range 12 {
		for range 30 + r.rng.IntN(60) {
			r.free()
		}
		if err := r.underLock(); err != nil || r.gaps > 0 {
			return err
		}
	}
	return nil
}

// A process that takes a file's lock reads what the last holder wrote, on another node or its own, though
// its daemon died and was succeeded any number of times, and though another node or its own set the
// file's mtime back meanwhile to one its kernel may hold.
func TestTheRestartRunReadsNoOldPageUnderTheLock(t *testing.T) {
	var checks, deaths, gaps int
	seeds.Run(t, 1, 100, func(seed uint64) {
		r := newRestartRun(t, seed, plants{}, false)
		if err := r.run(); err != nil {
			again := newRestartRun(t, seed, plants{}, true)
			_ = again.run()
			t.Fatalf("seed %d: %v, after:\n%s", seed, err, strings.Join(again.log[max(0, len(again.log)-120):], "\n"))
		}
		checks, deaths, gaps = checks+r.checks, deaths+r.deaths, gaps+r.gaps
	})
	t.Logf("%d reads under the lock, %d restarts, %d old pages after the kernel discarded a successor's first mtime", checks, deaths, gaps)
	if seeds.Default() && (checks < 2400 || deaths < 1000) {
		t.Fatal("the run read under the lock, or restarted the daemon, too seldom")
	}
}

// Planted, a successor that shows its kernel the stored mtime leaves it an old page (issue #603), as does
// one that counts the first it reads as shown, and a daemon that keeps off the last it showed alone (issue #606),
// each with a grant that leaves the pages, on a kernel with no gap to see that by.
func TestAnMtimeTheKernelMayHoldFailsTheRestartRun(t *testing.T) {
	for _, c := range []struct {
		name   string
		p      plants
		caught int // of 6000 seeds
	}{
		{"adoptedTrusted", plants{adoptedTrusted: true, lockKeepsPages: true}, 417},
		{"readTakenAsShown", plants{readTakenAsShown: true, lockKeepsPages: true}, 21},
		{"lastShownOnly", plants{lastShownOnly: true, lockKeepsPages: true}, 32},
	} {
		t.Run(c.name, func(t *testing.T) {
			if !seeds.Catch(t, nil, 1, seeds.For(c.caught, 6000), func(seed uint64) (bool, error) {
				return breaks(newRestartRun(t, seed, c.p, false).run(), invOldPage)
			}) {
				t.Error("no seed read an old page under the lock")
			}
		})
	}
}
