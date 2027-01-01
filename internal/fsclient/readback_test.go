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
