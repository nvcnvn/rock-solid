package sim_test

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
)

const oAppendWronly = 0o2001

// An append writes at the size the kernel holds, which no write fetches: after another node's
// close extended the file, an appender that opened before it writes over that close's bytes,
// and its next append goes on from its own end.
func TestAnAppendWritesAtTheSizeTheKernelHolds(t *testing.T) {
	c := newMounts(t, 1, 2, tier1)
	f := c.file("f", words(1, 0, 8))
	a, w := c.proc(0), c.proc(1)
	c.do(a, func() { a.Open("f", oAppendWronly) })
	c.session(w, oRDWR, func() { w.Write(8, words(2, 8, 8)) })
	c.do(a, func() { a.Append(words(3, 8, 8)) })
	c.do(a, func() { a.Append(words(3, 16, 8)) })
	ops := c.h.Ops()
	first, second := ops[len(ops)-2], ops[len(ops)-1]
	if first.Output[3] != 8 || second.Output[3] != 16 || string(f.data[8:]) != string(words(3, 8, 16)) {
		t.Fatalf("appends at %d and %d left %x past the first word, want at 8 and 16 over the other node's %x", first.Output[3], second.Output[3], f.data[8:], words(2, 8, 8))
	}
}

// A lock goes to the daemon as SETLKW of the whole file under the process's lock owner, its call
// waiting for the reply; an unlock goes as SETLK, and the close's FLUSH names the same owner.
func TestALockIsAskedOfTheDaemonAndWaitsForItsReply(t *testing.T) {
	c := newMounts(t, 1, 1, tier1)
	c.file("f", nil)
	d, p := c.d[0], c.proc(0)
	c.do(p, func() { p.Open("f", oRDWR) })
	var owners []uint64
	for _, step := range []struct {
		call func()
		op   fuseproto.Opcode
		typ  uint32
	}{{func() { p.Lock(true) }, fuseproto.OpSetlkw, 1}, {func() { p.Lock(false) }, fuseproto.OpSetlk, 2}, {p.Close, fuseproto.OpFlush, 0}} {
		step.call()
		d.take()
		var r fuseproto.Request
		if err := fuseproto.Decode(d.queue[0], &r); err != nil {
			t.Fatal(err)
		}
		if r.Opcode != step.op || r.Opcode != fuseproto.OpFlush && (r.Lock.Type != step.typ || r.Lock.Start != 0 || r.Lock.End != 1<<63-1) || !p.Busy() {
			t.Fatalf("sent %v %+v, busy %v; want %v of type %d over the whole file, waiting", r.Opcode, r.Lock, p.Busy(), step.op, step.typ)
		}
		owners = append(owners, r.LockOwner)
		c.pump()
		if p.Busy() || p.Errno != 0 {
			t.Fatalf("%v: busy %v, errno %d after its reply", step.op, p.Busy(), p.Errno)
		}
	}
	if owners[0] == 0 || owners[1] != owners[0] || owners[2] != owners[0] {
		t.Fatalf("lock owners %v, want one owner, not 0", owners)
	}
}

// While a write past the size the kernel holds is out, the kernel discards every attribute answer
// (FUSE_I_SIZE_UNSTABLE). A process counts a dropped answer it waited for only when the answer
// would have changed the size or mtime the kernel holds, and never another process's.
func TestAProcessCountsItsDroppedAnswersThatShowAChange(t *testing.T) {
	for _, changed := range []bool{false, true} {
		c := newMounts(t, 1, 1, tier1)
		f := c.file("f", words(1, 0, 8))
		w, r := c.proc(0), c.proc(0)
		c.do(r, func() { r.Open("f", oRDONLY) })
		c.do(w, func() { w.Open("f", oRDWR) })
		w.Write(8, words(2, 8, 8))
		c.holdWrites(0)
		if changed {
			f.version++
		}
		c.s.Advance(c.s.Time() + 1_000_001)
		r.Read(0, 8)
		c.holdWrites(0)
		if dropped := r.AttrDrop() != 0; dropped != changed || w.AttrDrop() != 0 {
			t.Errorf("changed %v: the reader counts a drop %v, the writer at %d", changed, dropped, w.AttrDrop())
		}
		c.pump()
	}
}
