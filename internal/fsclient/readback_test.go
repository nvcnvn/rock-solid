package fsclient

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A write fills page 0 and waits for page 1, which a READ holds; an open drops page 0 and its process reads it back from before
// the write. The write returns, a reader takes the new mtime and is yet to drop the page, and the writer reads its old bytes:
// the kernel's fill window (issue #185), which the own-writes check excuses. A daemon that answers a READ sent after the write
// with the bytes from before it puts the same page there, and is not excused.
func TestOwnWritesExcusesAPageReadBackDuringTheWriteAndNoneReadAfterIt(t *testing.T) {
	for _, after := range []bool{false, true} {
		h, _, ino := pagedFile(t, 2)
		s := sim.New(1, sim.DefaultSettings())
		hist := sim.NewHistory(s, 16)
		k := sim.NewMount(func() core.Tick { return h.ctx.Now }, hist)
		pass := func() { s.Advance(s.Time() + 1000) }
		next := func(op fuseproto.Opcode) []byte {
			fr, ok := k.Read()
			var rq fuseproto.Request
			if !ok || fuseproto.Decode(fr, &rq) != nil || rq.Opcode != op {
				t.Fatalf("the kernel sent opcode %d, %v, not %d", rq.Opcode, ok, op)
			}
			return fr
		}
		h.kernel(k, -1)
		w, r, back := k.Process(1), k.Process(2), k.Process(3)
		w.Open("f", 2)
		h.kernel(k, -1)
		r.Open("f", 0)
		h.kernel(k, -1)
		w.Read(0, 8)
		h.kernel(k, -1)
		old := bytes.Clone(h.data[ino])

		reread := func() {
			h.changedElsewhere(ino)
			back.Open("f", 0)
			h.kernel(k, -1)
			pass()
			back.MapRead(0, 8)
		}
		pass()
		if !after {
			r.MapRead(sim.PageSize, 8)
			held := next(fuseproto.OpRead)
			pass()
			w.Write(0, words(9, 0, 2*sim.PageSize))
			reread()
			h.kernel(k, -1)
			pass()
			h.frame(k, held)
			h.kernel(k, -1)
		} else {
			w.Write(0, words(9, 0, 2*sim.PageSize))
			h.kernel(k, -1)
			pass()
			reread()
			h.kernel(k, -1)
			h.data[ino] = old
			h.changedElsewhere(ino)
			back.Close()
			h.kernel(k, -1)
			reread()
			h.kernel(k, -1)
			h.changedElsewhere(ino)
		}
		if w.Busy() || back.Busy() {
			t.Fatalf("after %v: the write is busy %v, the read back %v", after, w.Busy(), back.Busy())
		}
		pass()
		h.ctx.Now += 2_000_000
		r.Read(0, 8)
		h.frame(k, next(fuseproto.OpGetattr))
		if !r.Busy() {
			t.Fatalf("after %v: the reader dropped the pages at once", after)
		}
		w.Read(0, 8)
		read := len(hist.Ops()) - 1
		if w.Busy() || !hist.BesideDrop(read) || !bytes.Equal(w.Data, words(1, 0, 8)) {
			t.Fatalf("after %v: the writer's read is busy %v with %x, not the old page to be dropped", after, w.Busy(), w.Data)
		}
		run := &fsRun{s: s, hist: hist, clients: 4, nodeOf: make([]int, 4), droppedReads: map[int]bool{}}
		if err := run.ownWrites(); (err != nil) != after {
			t.Errorf("read back after the write %v: the check says %v", after, err)
		}
	}
}

// A file's handle that answers direct I/O writes page 0, which the node cached before. Linux before 6.6 keeps the page, and the
// writer's node reads it once another thread stored the new mtime and has yet to drop it. The own-writes check excuses that
// read on such a kernel alone: one that drops the page after the write leaves none, and a page whose READ went out after
// the WRITE is the daemon's.
func TestOwnWritesExcusesAPageADirectWriteLeaves(t *testing.T) {
	for _, c := range []struct {
		k           sim.Kernel
		after, left bool
	}{{sim.Linux5_15, false, true}, {sim.Linux5_15, true, true}, {sim.Linux6_12a, false, false}, {sim.Linux6_18, false, false}} {
		h, _, ino := pagedFile(t, 1)
		s := sim.New(1, sim.DefaultSettings())
		hist := sim.NewHistory(s, 16)
		k := c.k.Mount(func() core.Tick { return h.ctx.Now }, hist)
		pass := func() { s.Advance(s.Time() + 1000) }
		h.kernel(k, -1)
		w, r, r2 := k.Process(1), k.Process(2), k.Process(3)
		r.Open("f", 0)
		r2.Open("f", 0)
		h.kernel(k, -1)
		r.Read(0, 8)
		h.kernel(k, -1)
		old := bytes.Clone(h.data[ino])
		h.m.unreported.add(unreported{ino: ino, errno: EIO}) // Which has an open answer direct I/O.
		w.Open("f", 2)
		h.kernel(k, -1)
		h.m.unreported.drop(ino)
		r.Read(0, 8)
		h.kernel(k, -1)
		pass()
		w.Write(0, words(9, 0, sim.PageSize))
		h.kernel(k, -1)
		if w.Busy() {
			t.Fatal("the write did not return")
		}
		pass()
		if c.after {
			h.data[ino] = old
			h.changedElsewhere(ino)
			h.ctx.Now += 2_000_000
			r.Read(0, 8)
			h.kernel(k, -1)
			h.changedElsewhere(ino)
			pass()
		}
		h.ctx.Now += 2_000_000
		r.Read(0, 8)
		r2.Read(0, 8)
		read := len(hist.Ops()) - 1
		asked, _ := k.Read()
		asked2, ok := k.Read()
		if !ok {
			t.Fatal("the reads asked for no attributes")
		}
		h.frame(k, asked)
		h.frame(k, asked2)
		stale := !r2.Busy() && bytes.Equal(r2.Data, words(1, 0, 8))
		if stale != c.left {
			t.Fatalf("kernel %v, read after %v: the old page is left %v, busy %v, %x", c.k, c.after, stale, r2.Busy(), r2.Data)
		}
		if !stale {
			continue
		}
		run := &fsRun{s: s, hist: hist, clients: 4, nodeOf: make([]int, 4), droppedReads: map[int]bool{}}
		if err := run.ownWrites(); (err != nil) != c.after || !hist.BesideDrop(read) {
			t.Errorf("read after the write %v: the check says %v", c.after, err)
		}
	}
}
