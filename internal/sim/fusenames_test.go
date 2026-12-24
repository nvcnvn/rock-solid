package sim_test

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

const oCreatExcl = 0o302

// Creates, renames and unlinks of two mounts' processes change the names both see, each answered as
// the names stand: a name made twice is EEXIST the second time, and one gone is ENOENT.
func TestNamesChangeAsTheDaemonAnswers(t *testing.T) {
	c := newMounts(t, 1, 2, tier1)
	a, b := c.proc(0), c.proc(1)
	errno := func(p *sim.Process, call func(), want int32) {
		t.Helper()
		c.s.Advance(c.s.Time() + 1)
		call()
		c.pump()
		if p.Busy() || p.Errno != want {
			t.Fatalf("busy %v, errno %d, want %d", p.Busy(), p.Errno, want)
		}
	}
	errno(a, func() { a.Create("t0", oCreatExcl) }, 0)
	ino := c.h.Ops()[0].Output[1]
	errno(a, func() { a.Write(0, words(1, 0, 8)) }, 0)
	errno(a, a.Close, 0)
	errno(b, func() { b.Create("t0", oCreatExcl) }, 17)
	errno(a, func() { a.Rename("t0", "s") }, 0)
	errno(b, func() { b.Unlink("t0") }, 2)
	errno(b, func() { b.Open("s", oRDWR) }, 0)
	ops := c.h.Ops()
	if got := ops[len(ops)-1].Output[1]; got != ino || ino == 0 {
		t.Fatalf("s opened inode %d, want %d, the one created as t0", got, ino)
	}
	errno(b, b.Close, 0)
	errno(b, func() { b.Unlink("s") }, 0)
	errno(a, func() { a.Open("s", oRDWR) }, 2)
	if n := c.d[1].ops[fuseproto.OpCreate]; n != 0 {
		t.Fatalf("the kernel sent %d CREATEs for a name it found present", n)
	}
	if w := sim.PackName("shared1"); sim.UnpackName(w) != "shared1" {
		t.Fatalf("a name packed as %#x reads %q", w, sim.UnpackName(w))
	}
}

// The kernel takes the attributes a CREATE brings whatever their age (fuse_create_open passes no attr_version): another node
// renames the new file and closes 8 bytes in it, and a process here opens it by the new name, before the CREATE's answer,
// of size 0, is taken. That process's append then goes to 0, over those bytes.
func TestAnOldCreatesAttributesAreTaken(t *testing.T) {
	c := newMounts(t, 1, 2, tier1)
	maker, opener, other := c.proc(0), c.proc(0), c.proc(1)
	d := c.d[0]
	maker.Create("t0", oCreatExcl)
	d.take()
	d.serve(d.queue[0])
	d.queue = nil
	d.take()
	d.hold(d.queue[0])
	d.queue = nil
	c.do(other, func() { other.Rename("t0", "f") })
	c.session(other, oRDWR, func() { other.Write(0, words(2, 0, 8)) })
	c.do(opener, func() { opener.Open("f", oAppendWronly) })
	d.deliver(d.held[0])
	d.held = nil
	c.pump()
	if maker.Busy() || maker.Errno != 0 {
		t.Fatalf("the create is busy %v, errno %d", maker.Busy(), maker.Errno)
	}
	c.do(opener, func() { opener.Append(words(3, 0, 8)) })
	ops := c.h.Ops()
	if at := ops[len(ops)-1].Output[3]; at != 0 {
		t.Errorf("the append went to %d, not to the size of the CREATE's answer", at)
	}
}

func (d *daemon) changeName(r *fuseproto.Request) []byte {
	f := d.st.names[string(r.Name)]
	if r.Opcode == fuseproto.OpCreate {
		if f != nil {
			return fuseproto.AppendError(nil, r.Unique, 17)
		}
		f = &sfile{ino: uint64(len(d.st.inos) + 2)}
		d.st.names[string(r.Name)], d.st.inos[f.ino] = f, f
		return fuseproto.AppendCreate(nil, r.Unique, &fuseproto.Entry{NodeID: f.ino, EntryValid: d.entryTTL, AttrValid: d.attrTTL, Attr: d.attr(f)}, fuseproto.Open{Fh: f.ino})
	}
	if f == nil {
		return fuseproto.AppendError(nil, r.Unique, 2)
	}
	if delete(d.st.names, string(r.Name)); r.Opcode == fuseproto.OpRename {
		d.st.names[string(r.NewName)] = f
	}
	return fuseproto.AppendEmpty(nil, r.Unique)
}
