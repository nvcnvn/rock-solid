package fsclient

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// The daemon has the WRITE in hand and answers a READ the kernel sent after it with the bytes from before it (the plant
// readPastWrite): the daemon's fault, not the kernel's fill window, whose READ goes out before the WRITE.
func TestOwnWritesExcusesNoReadAnsweredPastAWriteInHand(t *testing.T) {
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
	pass()

	w.Write(0, words(9, 0, 2*sim.PageSize))
	write := next(fuseproto.OpWrite)
	pass()
	h.changedElsewhere(ino)
	back.Open("f", 0)
	h.kernel(k, -1)
	pass()
	back.MapRead(0, 8)
	h.kernel(k, -1)
	pass()
	h.frame(k, write)
	h.kernel(k, -1)
	if w.Busy() || back.Busy() {
		t.Fatalf("the write is busy %v, the read back %v", w.Busy(), back.Busy())
	}
	h.changedElsewhere(ino)
	pass()
	h.ctx.Now += 2_000_000
	r.Read(0, 8)
	h.frame(k, next(fuseproto.OpGetattr))
	w.Read(0, 8)
	read := len(hist.Ops()) - 1
	if !r.Busy() || w.Busy() || !hist.BesideDrop(read) || !bytes.Equal(w.Data, words(1, 0, 8)) {
		t.Fatalf("the writer's read is busy %v with %x, not the old page to be dropped", w.Busy(), w.Data)
	}
	run := &fsRun{s: s, hist: hist, clients: 4, nodeOf: make([]int, 4), droppedReads: map[int]bool{}}
	if run.ownWrites() == nil {
		t.Error("the own-writes check excuses a READ the daemon answered past a WRITE it had in hand")
	}
}
