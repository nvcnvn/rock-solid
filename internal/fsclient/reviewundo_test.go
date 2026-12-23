package fsclient

import (
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// reviewRun is two nodes that write blocks of pages of their own of one file, each behind a kernel
// that keeps a size of its own (ks) and undoes a failed direct call by it.
type reviewRun struct {
	t      *testing.T
	r      *rand.Rand
	n      [2]*mount
	fh     [2]uint64
	ks     [2]uint64
	end    [2]uint64 // of what the node acknowledged and has not committed
	commit uint64
	ino    uint64
	call   uint64
	may    map[uint64]map[uint64]bool // the calls a page may read as; 0, or none, is zeros
	// left are the undone calls whose bytes may lie at a page past the end; strict refuses them in the range
	// of a later call that failed too.
	left   map[uint64][]uint64
	strict bool
	dirty  [2]bool
	log    []string
}

const reviewBase, reviewPages, reviewBlock = core.ChunkSize - 32*pieceLen, 64, 4

func (r *reviewRun) note(f string, a ...any) { r.log = append(r.log, fmt.Sprintf(f, a...)) }

func (r *reviewRun) bad(f string, a ...any) {
	r.t.Helper()
	for _, l := range r.log {
		r.t.Log(l)
	}
	r.t.Fatalf(f, a...)
}

func (r *reviewRun) set(off uint64, ids ...uint64) {
	r.may[off] = map[uint64]bool{}
	for _, id := range ids {
		r.may[off][id] = true
	}
}

func (r *reviewRun) add(off, id uint64) {
	if r.may[off] == nil {
		r.set(off, 0)
	}
	r.may[off][id] = true
}

func (r *reviewRun) trueEnd() uint64 { return max(r.commit, r.end[0], r.end[1]) }

// write is one direct call of node i of k pages at off, some parts of which fail with odds in 100.
func (r *reviewRun) write(i int, off uint64, k, odds int) {
	h, before := r.n[i], r.trueEnd()
	r.call++
	h.held = true
	var us []uint64
	for p := range k {
		q := directAt(r.ino, r.fh[i], off+uint64(p)*pieceLen)
		q.Data = words(r.call, int64(p)*pieceLen, pieceLen)
		us = append(us, h.send(q))
	}
	for range 2000 {
		if len(h.reads)+len(h.chunks)+len(h.sent) == 0 {
			break
		}
		x := r.r.IntN(len(h.reads) + len(h.chunks) + len(h.sent))
		switch {
		case x < len(h.reads):
			rd := h.reads[x]
			if rd.Poll && (len(h.chunks)+len(h.sent) > 0 || slices.ContainsFunc(h.reads, func(p Read) bool { return !p.Poll })) {
				continue // the purger here wants each drain answered at once, and one waits for all in hand
			}
			h.reads = append(h.reads[:x:x], h.reads[x+1:]...)
			h.answerRead(rd)
		case x < len(h.reads)+len(h.chunks):
			x -= len(h.reads)
			c := h.chunks[x]
			h.chunks = append(h.chunks[:x:x], h.chunks[x+1:]...)
			o := h.m.waits[c.Token].o
			if !c.Read && c.Punch == 0 && o.step == writeChunk && !o.flush && r.r.IntN(100) < odds {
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
	h.held = false
	failed, landed := false, uint64(0)
	var ok []bool
	for p, u := range us {
		e, _ := h.reply(u)
		ok = append(ok, e == 0)
		if e != 0 {
			failed = true
		} else {
			landed = off + uint64(p+1)*pieceLen
		}
	}
	r.note("node %d: call %d at page %d, %d pages, landed %v; its kernel held %d, true end %d", i, r.call, pg(off), k, ok, pg(r.ks[i]), pg(before))
	if !failed {
		for p := range k {
			r.set(off+uint64(p)*pieceLen, r.call)
		}
		r.end[i] = max(r.end[i], landed)
		r.ks[i] = max(r.ks[i], landed)
		r.dirty[i] = true
		return
	}
	r.dirty[i] = true
	visible := before
	if landed > 0 && r.r.IntN(4) == 0 {
		r.note("another process's fsync before the undoing")
		h.ok(h.datasync(r.ino, r.fh[i]))
		r.commit, r.end[i] = max(r.commit, r.end[i], landed), 0
		visible = max(visible, r.commit)
	}
	if landed > 0 && r.r.IntN(6) == 0 {
		r.ks[i] = h.getattrSize(r.ino)
		visible = max(visible, r.ks[i])
		if landed > max(r.commit, r.end[i]) {
			r.end[i] = max(r.end[i], landed)
		}
		r.note("a stat before the undoing: %d", pg(r.ks[i]))
	}
	for p := range k {
		at := off + uint64(p)*pieceLen
		switch {
		case at >= visible && ok[p]:
			r.left[at] = append(r.left[at], r.call)
		case ok[p]:
			r.add(at, r.call)
		case at < visible && at >= before && !r.strict:
			for _, id := range r.left[at] {
				r.add(at, id)
			}
		}
	}
	if off+uint64(k)*pieceLen <= r.ks[i] {
		return
	}
	e, _ := h.cut(r.ino, r.fh[i], r.ks[i], CallWrite)
	if e != 0 {
		r.bad("the undoing answered %d", e)
	}
	r.ks[i] = h.getattrSize(r.ino)
	r.stat(i)
}

func pg(off uint64) int { return int(int64(off)-int64(reviewBase)) / pieceLen }

func (r *reviewRun) stat(i int) {
	got, want := r.n[i].getattrSize(r.ino), max(r.commit, r.end[i])
	r.ks[i] = got
	if got != want {
		r.bad("node %d stats %d, want %d", i, pg(got), pg(want))
	}
}

func (r *reviewRun) sync(i int) {
	r.note("node %d fsyncs", i)
	r.n[i].ok(r.n[i].datasync(r.ino, r.fh[i]))
	r.commit, r.end[i], r.dirty[i] = max(r.commit, r.end[i]), 0, false
	if s := r.n[i].attr(r.ino).Size; s != r.commit {
		r.bad("committed %d, want %d", pg(s), pg(r.commit))
	}
	r.check()
}

// check reads what is committed, but where a node has bytes of its own uncommitted.
func (r *reviewRun) check() {
	r.t.Helper()
	if r.n[0].m.cfg.Grants != nil && r.dirty[0] {
		return
	}
	d := r.n[0].data[r.ino]
	for at := uint64(reviewBase); at < r.commit; at += pieceLen {
		var id uint64
		if at+8 <= uint64(len(d)) {
			id = binary.LittleEndian.Uint64(d[at:]) >> 32
		}
		if ok := r.may[at]; !ok[id] && (id != 0 || ok != nil) {
			r.bad("page %d reads as call %d, may be %v", pg(at), id, ok)
		}
	}
}

func reviewOne(t *testing.T, seed uint64, cfg Config) {
	r := &reviewRun{t: t, strict: os.Getenv("REVIEW_STRICT") != "", left: map[uint64][]uint64{}, r: rand.New(rand.NewPCG(seed, 1)), may: map[uint64]map[uint64]bool{}}
	a := newMount(t, cfg)
	a.ctx.Now = 1
	r.ino, r.fh[0] = a.create(meta.RootInode, "f")
	a.ok(a.write(r.ino, r.fh[0], reviewBase-pieceLen, words(1, 0, pieceLen)))
	a.ok(a.datasync(r.ino, r.fh[0]))
	b := otherNode(a)
	r.fh[1] = b.open(r.ino).Fh
	a.peers = []*mount{a, b}
	b.peers = a.peers
	r.n, r.call, r.commit = [2]*mount{a, b}, 1, reviewBase
	r.ks = [2]uint64{reviewBase, reviewBase}
	r.note("seed %d", seed)
	done := false
	defer func() {
		if !done && t.Failed() {
			t.Logf("seed %d", seed)
		}
	}()
	for range 14 {
		i := r.r.IntN(2)
		switch x := r.r.IntN(12); {
		case x < 7:
			b := r.r.IntN(reviewPages/reviewBlock/2)*2 + i
			odds := 0
			if r.r.IntN(2) == 0 {
				odds = 40
			}
			r.write(i, reviewBase+uint64(b*reviewBlock)*pieceLen, 1+r.r.IntN(reviewBlock), odds)
		case x < 9:
			r.sync(i)
		case x == 9:
			r.stat(i)
		case x == 10: // grow, by a truncate or a fallocate, everything synced first or not
			own := max(r.commit, r.end[i])
			s := r.trueEnd() + uint64(r.r.IntN(6))*pieceLen
			if r.r.IntN(2) == 0 {
				r.note("node %d truncates up to %d", i, pg(s))
				if e, _ := r.n[i].cut(r.ino, r.fh[i], s, CallTruncate); e != 0 {
					r.bad("truncate up answered %d", e)
				}
			} else if s > reviewBase {
				r.note("node %d fallocates to %d", i, pg(s))
				r.n[i].ok(r.n[i].send(fuseproto.Request{Opcode: fuseproto.OpFallocate, NodeID: r.ino, Fh: r.fh[i], Length: s}))
				if s <= own { // inside what the node shows, which commits nothing
					s = r.commit
				}
			}
			r.commit = max(r.commit, s)
			r.stat(i)
			r.check()
		default: // a program's cut, all synced and both nodes current
			r.sync(0)
			r.sync(1)
			s := reviewBase + uint64(r.r.IntN(pg(r.commit)+1))*pieceLen
			r.note("node %d truncates to %d", i, pg(s))
			if e, _ := r.n[i].cut(r.ino, r.fh[i], s, CallTruncate); e != 0 {
				r.bad("truncate answered %d", e)
			}
			r.commit = s
			for at := range r.may {
				if at >= s {
					delete(r.may, at)
				}
			}
			r.ks[i] = s
			r.stat(1 - i)
		}
	}
	r.sync(0)
	r.sync(1)
	r.stat(0)
	r.stat(1)
	done = true
}

// Whatever parts of a call failed, its kernel's undoing leaves each node's acknowledged bytes, every size
// right, and zeros in each gap a later write, truncate or fallocate of either node makes over the call.
func TestReviewUndoingBesideAnotherNode(t *testing.T) {
	from, n := uint64(0), uint64(800)
	if s, err := strconv.ParseUint(os.Getenv("REVIEW_SEED"), 10, 64); err == nil {
		from, n = s, 1
	}
	if s, err := strconv.ParseUint(os.Getenv("REVIEW_FROM"), 10, 64); err == nil {
		from = s
	}
	for _, wb := range []bool{false, true} {
		t.Run(fmt.Sprintf("writeback=%t", wb), func(t *testing.T) {
			for s := from; s < from+n; s++ {
				cfg := Config{}
				if wb {
					cfg = Config{Grants: granted(0, 1<<10), WriteBack: 1 << 20}
				}
				reviewOne(t, s, cfg)
			}
		})
	}
}
