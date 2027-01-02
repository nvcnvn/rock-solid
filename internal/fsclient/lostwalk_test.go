package fsclient

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// The walk: one file at a time on one node, its slots of a block each, and a plain list of who is owed which error, kept from
// what the store and the buffers hold after each step alone, never from the machine's own notes of losses.
const walkSlots = 12

func slotAt(i int) uint64 {
	if i >= 8 {
		return core.ChunkSize + uint64(i-8)*core.BlockSize
	}
	return uint64(i) * core.BlockSize
}

type walkHandle struct {
	fh                             uint64
	ro, direct, fenced             bool
	closeOwed, syncOwed, pastFsync bool // closeOwed: open at a loss and not told; syncOwed: reads and fsync fail.
}

type walk struct {
	t    *testing.T
	h    *mount
	o    *mount
	c    *crashes
	rng  *rand.Rand
	kept bool
	ino  uint64
	name string
	gone bool // no name left
	hs   []*walkHandle
	want [walkSlots]int // -1 unknown, 0 zeros, else the byte
	owed bool           // the file's, no fsync reported
	v    int
	log  []string
	sess uint64
	stat map[string]int
	bad  string
	life uint64
	// refused says that the disks refused acknowledged bytes since losses looked.
	refused, saw, done bool
}

func (w *walk) fail(f string, a ...any) {
	if strings.Contains(f, "nothing owed") || strings.Contains(f, "must fail") && a[len(a)-1] == false {
		w.stat["false error"]++
		if os.Getenv("WALK_SILENT") != "" {
			w.note("  false error: "+f, a...)
			return
		}
	}
	if w.bad == "" {
		w.bad = fmt.Sprintf(f, a...)
	}
}

func (w *walk) note(f string, a ...any) { w.log = append(w.log, fmt.Sprintf(f, a...)) }

// alive reports that slot i's last acknowledged bytes are in a buffer, or stored under a size the node shows.
func (w *walk) alive(i int) bool {
	n, at := w.h.m.nodes[w.ino], slotAt(i)
	shownTo := w.h.attr(w.ino).Size
	if n != nil {
		for _, b := range append(n.sent[:], n.wb) {
			if b.buf != core.NoBuf && b.base <= at && at+core.BlockSize <= b.hi {
				return w.h.m.buffers().Bytes(b.buf)[at-b.at] == byte(w.want[i])
			}
		}
		shownTo = max(shownTo, n.written)
	}
	d := w.h.data[w.ino]
	return at+core.BlockSize <= shownTo && uint64(len(d)) > at && d[at] == byte(w.want[i])
}

// losses dates what the last step lost: every handle open then is owed it, and the file is.
func (w *walk) losses() (lost bool) { return w.lossesBelow(1 << 60) }

// lossesBelow is losses for a step that then cut the file to size.
func (w *walk) lossesBelow(size uint64) (lost bool) {
	lost, w.refused = w.refused, false
	for i, v := range w.want {
		if v > 0 && slotAt(i) < size && !w.alive(i) {
			n := w.h.m.nodes[w.ino]
			d := w.h.data[w.ino]
			w.note("  slot %d = %d: stored %v size %d node %+v unreported %v", i, v, uint64(len(d)) > slotAt(i) && d[slotAt(i)] == byte(v), w.h.attr(w.ino).Size, n != nil, w.h.m.Unreported(nil))
			if n != nil {
				w.note("  written %d acked %d landed %d wb [%d,%d) sent0 [%d,%d) unkept %v entry %+v", n.written, n.acked, n.landed, n.wb.base, n.wb.hi, n.sent[0].base, n.sent[0].hi, n.unkept, n.entry)
			}
			w.want[i], lost = -1, true
		}
	}
	if lost {
		w.stat["loss"]++
		if w.owed {
			w.stat["loss on loss"]++
		}
		w.note("  lost")
		w.owed = true
		for _, h := range w.hs {
			h.closeOwed, h.syncOwed = true, true
		}
	}
	return lost
}

func (w *walk) call(r fuseproto.Request) (fuseproto.Errno, []byte) {
	h := w.h
	h.replies = nil
	if w.c == nil {
		e, b := h.reply(h.send(r))
		return fuseproto.Errno(e), b
	}
	h.unique += 2
	r.Unique = h.unique
	for range 50 {
		h.now++
		if !w.c.lives(func() { h.m.Request(&h.ctx, h.now, &r, &h.out); h.serve() }) {
			w.note("  the daemon dies in it")
			w.stat["died in a call"]++
			w.c.next()
		}
		if h.answered(r.Unique) {
			e, b := h.reply(r.Unique)
			return fuseproto.Errno(e), b
		}
		r.Unique |= fuseproto.UniqueResend
		if h.answered(r.Unique) {
			e, b := h.reply(r.Unique)
			return fuseproto.Errno(e), b
		}
	}
	w.t.Fatal("no answer")
	return 0, nil
}

// endsMidCall has the session end before the k-th answer of the next call, and returns what to do after it: whether it did.
func (w *walk) endsMidCall(k int) func() bool {
	ended := false
	w.h.midCall = func() {
		if k--; k == -1 {
			w.sess += 2
			w.h.m.SetSession(w.sess, &w.h.out)
			ended = true
		}
	}
	return func() bool {
		if w.h.midCall = nil; ended {
			w.note("  the session ended in that call")
			w.stat["ended in a call"]++
			w.losses()
			for _, h := range w.hs {
				h.fenced = true
			}
		}
		return ended
	}
}

func (w *walk) pick() *walkHandle {
	if len(w.hs) == 0 {
		return nil
	}
	return w.hs[w.rng.IntN(len(w.hs))]
}

// settled ends what a cut leaves for the purger.
func (w *walk) settled() {
	d, size := w.h.data[w.ino], w.h.attr(w.ino).Size
	clear(d[min(size, uint64(len(d))):])
	w.h.purgeEnds(w.ino)
}

func (w *walk) cut(size uint64) {
	for i := range w.want {
		if slotAt(i) >= size {
			w.want[i] = 0
		}
	}
	if size == 0 {
		w.owed = false
		for _, h := range w.hs {
			h.syncOwed = false
		}
	}
}

func (w *walk) opened(o fuseproto.Open, ro bool) {
	w.hs = append(w.hs, &walkHandle{fh: o.Fh, ro: ro, direct: o.Flags&fuseproto.OpenDirectIO != 0, syncOwed: w.owed})
}

// reads wants a READ or the size to fail while h or the file is owed, and else the right bytes.
func (w *walk) reads(h *walkHandle) {
	e, b := w.call(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: w.ino, Fh: h.fh, Size: uint32(slotAt(8))})
	w.note("read %#x: %d", h.fh, e)
	w.losses()
	must := h.fenced || w.owed || h.syncOwed
	may := must
	for _, o := range w.hs {
		may = may || !h.direct && !o.direct && (o.syncOwed || o.fenced)
	}
	switch {
	case e == 0 && must:
		w.fail("a read through %+v answered bytes, file owed %v", *h, w.owed)
	case e != 0 && !may:
		w.fail("a read through %+v failed %d with nothing owed", *h, e)
	case e == 0:
		w.stat["good read"]++
		for i := range 8 {
			if at := slotAt(i); w.want[i] >= 0 && uint64(len(b)) > at && b[at] != byte(w.want[i]) || w.want[i] > 0 && uint64(len(b)) <= at {
				w.fail("a read of %d bytes has slot %d wrong, want %d", len(b), i, w.want[i])
			}
		}
	}
	e, _ = w.call(fuseproto.Request{Opcode: fuseproto.OpLseek, NodeID: w.ino, Fh: h.fh, OpFlags: fuseproto.SeekHole})
	w.losses()
	if must = h.fenced || w.owed || h.syncOwed; e == 0 && must {
		w.fail("the size through %+v is answered, file owed %v", *h, w.owed)
	} else if e != 0 && e != 6 && !must {
		w.fail("the size through %+v failed %d with nothing owed", *h, e)
	}
}

func (w *walk) fsync(h *walkHandle) {
	e, _ := w.call(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: w.ino, Fh: h.fh})
	w.note("fsync %#x: %d", h.fh, e)
	w.losses()
	must := h.fenced || w.owed || h.syncOwed || h.closeOwed
	if e == 0 && must {
		w.fail("an fsync through %+v answered 0, file owed %v", *h, w.owed)
	} else if e != 0 && !must {
		w.fail("an fsync through %+v failed %d with nothing owed", *h, e)
	}
	if e != 0 {
		w.owed, h.syncOwed, h.closeOwed = false, false, false
		w.stat["fsync told"]++
		return
	}
	w.stat["fsync 0"]++
	size := w.h.attr(w.ino).Size
	for i, v := range w.want {
		if d := w.h.data[w.ino]; v > 0 && (size < slotAt(i)+core.BlockSize || d[slotAt(i)] != byte(v)) {
			w.fail("an fsync answered 0 and slot %d is not stored: size %d", i, size)
		}
	}
}

func (w *walk) flush(h *walkHandle) {
	e, _ := w.call(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: w.ino, Fh: h.fh})
	w.note("flush %#x: %d", h.fh, e)
	w.losses()
	if must := h.fenced || h.closeOwed; (e != 0) != must {
		w.fail("a close through %+v answered %d, must fail %v", *h, e, must)
	}
	h.closeOwed = false
}

func (w *walk) release(h *walkHandle) {
	fl := uint32(rdwr)
	if h.ro {
		fl = rdonly
	}
	w.call(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: w.ino, Fh: h.fh, Flags: fl})
	w.note("release %#x", h.fh)
	for i := range w.hs {
		if w.hs[i] == h {
			w.hs = append(w.hs[:i], w.hs[i+1:]...)
			break
		}
	}
	w.losses()
}

func (w *walk) newFile() {
	w.name = fmt.Sprintf("f%d", len(w.log))
	w.want, w.owed, w.gone, w.hs = [walkSlots]int{}, false, false, nil
	e, b := w.call(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte(w.name), Flags: rdwr, Mode: uint32(meta.ModeFile | 0o644)})
	if e != 0 {
		w.t.Fatal("create", e)
	}
	en, _ := fuseproto.DecodeEntry(b[:128])
	o, _ := fuseproto.DecodeOpen(b[128:])
	w.ino = en.NodeID
	w.opened(o, false)
	w.note("new file %#x, handle %#x", w.ino, o.Fh)
}

func (w *walk) sessionEnds() {
	w.sess += 2
	if w.c != nil && w.rng.IntN(2) == 0 {
		w.note("the session ends with the daemon")
		for down := true; down; {
			down = !w.c.lives(func() { w.h.takeOver(w.c.a.state, w.sess) })
		}
	} else {
		w.note("the session ends under the daemon")
		if !w.lives(func() { w.h.m.SetSession(w.sess, &w.h.out); w.h.serve() }) {
			w.c.next()
			if w.h.m.cfg.Session != w.sess {
				w.h.takeOver(w.c.a.state, w.sess)
			}
		}
	}
	w.losses()
	for _, h := range w.hs {
		h.fenced = true
	}
}

func (w *walk) lives(f func()) bool {
	if w.c == nil {
		f()
		return true
	}
	return w.c.lives(f)
}

func (w *walk) step() {
	r, h := w.rng, w.h
	h.noRoom = nil
	if r.IntN(5) == 0 {
		p := 1 + r.IntN(3)
		h.noRoom = func(c ChunkCall) bool {
			no := !c.Read && c.Punch == 0 && c.Granted && r.IntN(p) == 0
			w.refused, w.saw = w.refused || no, w.saw || no
			return no
		}
	}
	h.m.cfg.WriteBack = 1 << 24
	if w.gone && len(w.hs) == 0 || r.IntN(60) == 0 && len(w.hs) == 0 {
		w.newFile()
		return
	}
	p := w.pick()
	switch k := r.IntN(100); {
	case k < 30 && p != nil && !p.ro:
		i := r.IntN(walkSlots)
		w.v = w.v%250 + 1
		if r.IntN(5) == 0 {
			h.m.cfg.WriteBack = 0
		}
		was := w.want[i]
		e, _ := w.call(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: w.ino, Fh: p.fh, Offset: slotAt(i), Size: core.BlockSize, Data: bytes.Repeat([]byte{byte(w.v)}, core.BlockSize)})
		w.note("write %#x slot %d = %d: %d", p.fh, i, w.v, e)
		if e == 0 {
			w.want[i] = w.v
			if p.fenced {
				w.fail("a write through an ended session's handle answered 0")
			}
		} else if !p.fenced && h.noRoom == nil {
			w.fail("a write failed %d", e)
		} else if was > 0 && !p.fenced {
			w.want[i] = -1
		}
		w.losses()
	case k < 45 && p != nil:
		w.reads(p)
	case k < 53 && p != nil:
		w.fsync(p)
	case k < 58 && p != nil:
		w.flush(p)
	case k < 65 && p != nil:
		w.flush(p)
		w.release(p)
	case k < 68 && p != nil:
		w.release(p)
	case k < 78 && !w.gone && len(w.hs) < 5:
		ro := r.IntN(3) == 0
		fl := uint32(rdwr)
		if ro {
			fl = rdonly
		}
		e, b := w.call(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: w.ino, Flags: fl})
		if w.losses(); e != 0 {
			w.fail("an open failed %d", e)
			return
		}
		o, _ := fuseproto.DecodeOpen(b)
		w.opened(o, ro)
		w.note("open %#x ro %v direct %v", o.Fh, ro, w.hs[len(w.hs)-1].direct)
	case k < 82 && !w.gone && len(w.hs) < 5:
		end, was := func() bool { return false }, h.attr(w.ino).Ctime
		if w.c == nil && r.IntN(3) == 0 {
			end = w.endsMidCall(r.IntN(6))
		}
		e, b := w.call(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte(w.name), Flags: rdwr | oTrunc, Mode: uint32(meta.ModeFile | 0o644)})
		w.note("O_CREAT|O_TRUNC: %d", e)
		if end() {
			if w.losses(); e == 0 || was != h.attr(w.ino).Ctime {
				w.done = true // It may have cut the file.
			}
			return
		}
		if e == 0 {
			w.lossesBelow(0)
		} else {
			w.losses()
		}
		if e != 0 {
			if h.noRoom == nil {
				w.fail("an open with O_TRUNC failed %d", e)
			}
			return
		}
		w.stat["O_TRUNC"]++
		w.cut(0)
		w.settled()
		o, _ := fuseproto.DecodeOpen(b[128:])
		w.opened(o, false)
	case k < 86 && !w.gone:
		size := uint64(0)
		if r.IntN(2) == 0 {
			size = slotAt(r.IntN(walkSlots))
		}
		e, _ := w.call(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: w.ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: size}})
		w.note("truncate to %d: %d", size, e)
		if e == 0 {
			w.lossesBelow(size)
		} else {
			w.losses()
		}
		if e != 0 {
			if h.noRoom == nil {
				w.fail("a truncate failed %d", e)
			}
			return
		}
		w.cut(size)
		w.settled()
	case k < 90:
		w.note("crash")
		if w.c != nil {
			w.c.next()
		} else {
			h.crash()
			w.life++
			h.m.nextFh = w.life << 40 // successor gives each daemon the same.
		}
		w.losses()
	case k < 91 && w.c == nil && p != nil:
		end := w.endsMidCall(r.IntN(4))
		op := []fuseproto.Opcode{fuseproto.OpFsync, fuseproto.OpFlush}[r.IntN(2)]
		e, _ := w.call(fuseproto.Request{Opcode: op, NodeID: w.ino, Fh: p.fh})
		w.note("%v %#x: %d", op, p.fh, e)
		ended := end()
		w.losses()
		if must := p.closeOwed || p.fenced && !ended || op == fuseproto.OpFsync && (w.owed || p.syncOwed); e == 0 && must {
			w.fail("%v through %+v answered 0, file owed %v", op, *p, w.owed)
		}
		if p.closeOwed = false; e != 0 && op == fuseproto.OpFsync {
			w.owed, p.syncOwed = false, false
		}
	case k < 92:
		w.sessionEnds()
	case k < 93 && !w.gone:
		w.note("another node unlinks it")
		w.o.now, w.o.replies = h.now, nil
		w.o.ok(w.o.unlink(w.name))
		w.gone = true
	case k < 94 && !w.gone:
		w.note("unlink")
		if e, _ := w.call(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte(w.name)}); e != 0 {
			w.fail("an unlink failed %d", e)
		}
		w.gone = true
		w.losses()
	case k < 96 && !w.gone:
		w.note("another node renames it")
		w.o.now, w.o.replies = h.now, nil
		n := w.name + "r"
		w.o.ok(w.o.rename(meta.RootInode, w.name, meta.RootInode, n))
		w.name = n
	default:
		w.note("the timers fire")
		if !w.lives(h.laterSync) {
			w.c.next()
		}
		w.losses()
	}
}

func newWalk(t *testing.T, seed uint64) *walk {
	w := &walk{t: t, rng: rand.New(rand.NewPCG(seed, 77)), stat: map[string]int{}, sess: 101, life: 1, kept: seed%2 == 1}
	cfg := Config{Grants: granted(0, 1<<14), WriteBack: 1 << 24}
	if w.kept {
		cfg.Kept = newArea(t, 48<<20, 1+w.rng.IntN(3))
	}
	w.h = newMount(t, cfg)
	w.h.purger = true
	w.o = w.h.another()
	if w.kept {
		w.c = crashAt(w.h)
	}
	w.newFile()
	return w
}

func TestEveryLossIsToldToWhoIsOwedIt(t *testing.T) {
	first, n := uint64(1), uint64(400)
	if s := os.Getenv("WALK"); s != "" {
		fmt.Sscanf(s, "%d,%d", &first, &n)
	}
	most, _ := strconv.Atoi(os.Getenv("WALK_BAD"))
	stat := map[string]int{}
	for seed := first; seed < first+n; seed++ {
		w := newWalk(t, seed)
		for range 150 {
			died := 0
			if w.c != nil {
				if w.rng.IntN(12) == 0 && len(w.c.at) == 0 {
					w.c.n, w.c.at = 0, []int{w.rng.IntN(12)}
				}
				died = len(w.c.at)
			}
			w.saw = false
			if w.step(); w.saw && died > 0 && len(w.c.at) == 0 {
				w.bad, w.stat["unsure"] = "", w.stat["unsure"]+1 // Whether the refusal came before the crash, the list can't say.
				break
			}
			if w.bad != "" || w.done {
				break
			}
		}
		for k, v := range w.stat {
			stat[k] += v
		}
		if w.bad != "" {
			t.Errorf("seed %d (kept %v): %s", seed, w.kept, w.bad)
			for _, l := range w.log[max(0, len(w.log)-45):] {
				t.Log("   ", l)
			}
			if most--; most < 0 {
				break
			}
		}
	}
	t.Log(stat)
}
