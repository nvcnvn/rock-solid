package fsclient

import (
	"encoding/binary"
	"fmt"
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

// undoRun is two nodes that write blocks of pages of their own of one file across a chunk's end with
// O_DIRECT, each behind a kernel that undoes a failed call by the size it holds.
type undoRun struct {
	t     *testing.T
	r     *rand.Rand
	nodes [2]*mount
	fh    [2]uint64
	// kernel is the size each node's kernel holds, own the end of what each node acknowledged and has not
	// committed, and size the committed one.
	kernel, own [2]uint64
	size        uint64
	ino         uint64
	call        uint64
	// may is the calls whose bytes a page may read as, 0 standing for zeros, and left the undone calls whose
	// bytes may lie at a page past the end.
	may  map[uint64]map[uint64]bool
	left map[uint64][]uint64
	// buffered is set while the first node may hold bytes in its write-back buffer.
	buffered bool
	log      []string
}

const undoBase, undoPages, undoBlock = core.ChunkSize - 32*pieceLen, 64, 4

func undoPage(off uint64) int { return int(int64(off)-int64(undoBase)) / pieceLen }

func (r *undoRun) note(f string, a ...any) { r.log = append(r.log, fmt.Sprintf(f, a...)) }

func (r *undoRun) bad(f string, a ...any) {
	r.t.Helper()
	for _, l := range r.log {
		r.t.Log(l)
	}
	r.t.Fatalf(f, a...)
}

func (r *undoRun) reads(at uint64, call uint64) {
	if r.may[at] == nil {
		r.may[at] = map[uint64]bool{0: true}
	}
	r.may[at][call] = true
}

// serve answers what the nodes' machines asked for in a random order, and fails chunk writes of WRITEs of
// h's call with the given odds in 100.
func (r *undoRun) serve(h *mount, odds int) {
	for len(h.reads)+len(h.chunks)+len(h.sent) > 0 {
		x := r.r.IntN(len(h.reads) + len(h.chunks) + len(h.sent))
		switch {
		case x < len(h.reads):
			rd := h.reads[x]
			if rd.Poll && (len(h.chunks)+len(h.sent) > 0 || slices.ContainsFunc(h.reads, func(p Read) bool { return !p.Poll })) {
				continue // The test's purger wants each drain answered at once, and one waits for the writes in hand.
			}
			h.reads = slices.Delete(h.reads, x, x+1)
			h.answerRead(rd)
		case x < len(h.reads)+len(h.chunks):
			x -= len(h.reads)
			c := h.chunks[x]
			h.chunks = slices.Delete(h.chunks, x, x+1)
			if o := h.m.waits[c.Token].o; !c.Read && c.Punch == 0 && o.step == writeChunk && !o.flush && r.r.IntN(100) < odds {
				h.m.ChunkDone(&h.ctx, &chunkstore.Completion{Token: c.Token, Status: chunkstore.StatusNoSpace, Buf: core.NoBuf}, &h.out)
			} else {
				h.answerChunk(c)
			}
		default:
			s := h.sent[0]
			h.sent = h.sent[1:]
			h.answerTxn(s)
		}
		h.serve()
	}
}

// write is one direct call of node i of k pages at off, whose parts fail with the given odds in 100. After a
// failed one another process of the node may fsync or stat before the kernel undoes it.
func (r *undoRun) write(i int, off uint64, k, odds int) {
	h, before := r.nodes[i], max(r.size, r.own[0], r.own[1])
	r.call++
	h.held = true
	us, ok := make([]uint64, k), make([]bool, k)
	for p := range us {
		q := directAt(r.ino, r.fh[i], off+uint64(p)*pieceLen)
		q.Data = words(r.call, int64(p)*pieceLen, pieceLen)
		us[p] = h.send(q)
	}
	r.serve(h, odds)
	h.held = false
	landed := uint64(0)
	for p, u := range us {
		errno, _ := h.reply(u)
		if ok[p] = errno == 0; ok[p] {
			landed = off + uint64(p+1)*pieceLen
		}
	}
	r.note("node %d: call %d at page %d, parts landed %v; its kernel held %d", i, r.call, undoPage(off), ok, undoPage(r.kernel[i]))
	r.buffered = r.buffered || i == 0
	if !slices.Contains(ok, false) {
		for p := range ok {
			r.may[off+uint64(p)*pieceLen] = map[uint64]bool{r.call: true}
		}
		r.own[i], r.kernel[i] = max(r.own[i], landed), max(r.kernel[i], landed)
		return
	}
	end := before
	if landed > 0 && r.r.IntN(4) == 0 {
		r.note("an fsync before the undoing")
		h.ok(h.datasync(r.ino, r.fh[i]))
		r.size, r.own[i] = max(r.size, r.own[i], landed), 0
		end = max(end, r.size)
	}
	if landed > 0 && r.r.IntN(6) == 0 {
		r.kernel[i] = h.getattrSize(r.ino)
		r.note("a stat before the undoing: %d", undoPage(r.kernel[i]))
		end = max(end, r.kernel[i])
		if landed > r.size {
			r.own[i] = max(r.own[i], landed)
		}
	}
	for p, landed := range ok {
		at := off + uint64(p)*pieceLen
		switch {
		case landed && at >= end:
			r.left[at] = append(r.left[at], r.call)
		case landed:
			r.reads(at, r.call)
		case at >= before && at < end:
			for _, call := range r.left[at] {
				r.reads(at, call)
			}
		}
	}
	if off+uint64(k)*pieceLen <= r.kernel[i] {
		return
	}
	if errno, _ := h.cut(r.ino, r.fh[i], r.kernel[i], CallWrite); errno != 0 {
		r.bad("the undoing answered %d", errno)
	}
	r.stat(i)
}

func (r *undoRun) stat(i int) {
	want := max(r.size, r.own[i])
	if r.kernel[i] = r.nodes[i].getattrSize(r.ino); r.kernel[i] != want {
		r.bad("node %d stats %d, want %d", i, undoPage(r.kernel[i]), undoPage(want))
	}
}

func (r *undoRun) sync(i int) {
	r.note("node %d fsyncs", i)
	r.nodes[i].ok(r.nodes[i].datasync(r.ino, r.fh[i]))
	r.size, r.own[i], r.buffered = max(r.size, r.own[i]), 0, r.buffered && i != 0
	r.check()
}

// check reads the file as committed, unless bytes of it are in the first node's buffer.
func (r *undoRun) check() {
	r.t.Helper()
	h := r.nodes[0]
	if size := h.attr(r.ino).Size; size != r.size {
		r.bad("committed %d, want %d", undoPage(size), undoPage(r.size))
	}
	if h.m.cfg.Grants != nil && r.buffered {
		return
	}
	for at := uint64(undoBase); at < r.size; at += pieceLen {
		var call uint64
		if d := h.data[r.ino]; at+8 <= uint64(len(d)) {
			call = binary.LittleEndian.Uint64(d[at:]) >> 32
		}
		if may := r.may[at]; !may[call] && (call != 0 || may != nil) {
			r.bad("page %d reads as call %d, want one of %v", undoPage(at), call, may)
		}
	}
}

// grow raises the size by a truncate or a fallocate of node i.
func (r *undoRun) grow(i int) {
	h, size := r.nodes[i], max(r.size, r.own[0], r.own[1])+uint64(r.r.IntN(6))*pieceLen
	if r.r.IntN(2) == 0 {
		r.note("node %d truncates up to %d", i, undoPage(size))
		if errno, _ := h.cut(r.ino, r.fh[i], size, CallTruncate); errno != 0 {
			r.bad("the truncate up answered %d", errno)
		}
		r.size = size
	} else if size > undoBase {
		r.note("node %d fallocates to %d", i, undoPage(size))
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFallocate, NodeID: r.ino, Fh: r.fh[i], Length: size}))
		if size > max(r.size, r.own[i]) { // Inside what the node shows it commits nothing.
			r.size = size
		}
	}
	r.stat(i)
	r.check()
}

// shrink is a program's truncate on node i, with both nodes' writes synced.
func (r *undoRun) shrink(i int) {
	r.sync(0)
	r.sync(1)
	r.size = undoBase + uint64(r.r.IntN(undoPage(r.size)+1))*pieceLen
	r.note("node %d truncates to %d", i, undoPage(r.size))
	if errno, _ := r.nodes[i].cut(r.ino, r.fh[i], r.size, CallTruncate); errno != 0 {
		r.bad("the truncate answered %d", errno)
	}
	for at := range r.may {
		if at >= r.size {
			delete(r.may, at)
		}
	}
	r.stat(0)
	r.stat(1)
}

func runUndo(t *testing.T, seed uint64, cfg Config) {
	a := newMount(t, cfg)
	a.ctx.Now = 1
	r := &undoRun{t: t, r: rand.New(rand.NewPCG(sim.Salted(seed), 1)), may: map[uint64]map[uint64]bool{}, left: map[uint64][]uint64{},
		call: 1, size: undoBase, kernel: [2]uint64{undoBase, undoBase}}
	r.ino, r.fh[0] = a.create(meta.RootInode, "f")
	a.ok(a.write(r.ino, r.fh[0], undoBase-pieceLen, words(1, 0, pieceLen)))
	a.ok(a.datasync(r.ino, r.fh[0]))
	b := otherNode(a)
	r.fh[1] = b.open(r.ino).Fh
	r.nodes = [2]*mount{a, b}
	a.peers = r.nodes[:]
	b.peers = a.peers
	r.note("write-back %t", cfg.Grants != nil)
	for range 14 {
		i := r.r.IntN(2)
		switch x := r.r.IntN(12); {
		case x < 7:
			block := r.r.IntN(undoPages/undoBlock/2)*2 + i
			r.write(i, undoBase+uint64(block*undoBlock)*pieceLen, 1+r.r.IntN(undoBlock), 40*r.r.IntN(2))
		case x < 9:
			r.sync(i)
		case x == 9:
			r.stat(i)
		case x == 10:
			r.grow(i)
		default:
			r.shrink(i)
		}
	}
	r.sync(0)
	r.sync(1)
	r.stat(0)
	r.stat(1)
}

// Whatever parts of a direct call failed, and whatever came before the kernel undid it, both nodes keep what
// they acknowledged and see the file's true size, and a gap that a later write, truncate or fallocate of
// either leaves over the call reads zeros.
func TestUndoingADirectCallKeepsBothNodesBytesAndSizes(t *testing.T) {
	seeds.Run(t, 0, 100, func(seed uint64) {
		runUndo(t, seed, Config{})
		runUndo(t, seed, Config{Grants: granted(0, 1<<10), WriteBack: 1 << 20})
	})
}
