package sim_test

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A process that reads a page another process's answer has yet to drop gets the bytes from before a close
// ahead of its open, here as the daemon answered the open with keep_cache after that close. The history marks
// that read, which a check of what an older handle sees leaves out, but never one under the file's lock, which
// must see what its earlier holders wrote.
func TestAReadUnderALockBesideAPageDropIsNotExcused(t *testing.T) {
	for _, c := range []struct{ locked, letGo, excused bool }{{false, false, true}, {true, false, false}, {true, true, true}} {
		m := newMounts(t, 1, 2, func(d *daemon) { d.attrTTL, d.keep = 1, keepAlways })
		f := m.file("f", nil)
		a, r, other := m.proc(0), m.proc(1), m.proc(1)
		m.session(a, oRDWR, func() { a.Write(0, words(1, 0, 8)) })
		m.do(other, func() { other.Open("f", oRDWR) })
		m.do(other, func() { other.Read(0, 8) })
		m.session(a, oRDWR, func() { a.Write(0, words(2, 0, 8)) })
		m.do(r, func() { r.OpenInode(f.ino, oRDWR) })
		if c.locked {
			m.do(r, func() { r.Lock(true) })
		}
		if c.letGo {
			m.do(r, func() { r.Lock(false) })
		}
		m.s.Advance(m.s.Time() + 1_000_001)
		other.Read(0, 8)
		d := m.d[1]
		d.take()
		d.serve(d.queue[0])
		d.queue = nil
		r.Read(0, 8)
		read := len(m.h.Ops()) - 1
		if r.Busy() || string(r.Data) != string(words(1, 0, 8)) {
			t.Fatalf("%+v: the read is busy %v with %x, not the page to be dropped", c, r.Busy(), r.Data)
		}
		if b, broken := sim.CloseToOpen(m.h.Ops(), nil); !broken || b.Read != read {
			t.Errorf("%+v: the read keeps close-to-open", c)
		}
		if got := m.h.BesideDrop(read); got != c.excused {
			t.Errorf("%+v: excused %v", c, got)
		}
		m.pump()
		if m.do(r, func() { r.Read(0, 8) }); string(r.Data) != string(words(2, 0, 8)) || m.h.BesideDrop(len(m.h.Ops())-1) {
			t.Errorf("%+v: once the page is dropped a read returns %x, excused %v", c, r.Data, m.h.BesideDrop(len(m.h.Ops())-1))
		}
	}
}
