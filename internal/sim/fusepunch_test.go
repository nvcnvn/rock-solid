package sim_test

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A punch zeroes its range and no byte beside it, for a reader that holds the pages in its kernel and for one that reads them anew.
func TestAPunchZeroesItsRangeInThePagesHeldAndOnTheDaemon(t *testing.T) {
	const ps = sim.PageSize
	for _, r := range [][2]int64{{0, ps}, {8, 16}, {ps - 8, 16}, {ps - 8, 2*ps + 16}, {ps, ps + 8}, {0, 4 * ps}, {8, ps - 8}} {
		c := newMounts(t, 1, 1, tier1)
		want := words(1, 0, 4*ps)
		c.file("f", want)
		p := c.proc(0)
		c.do(p, func() { p.Open("f", oRDWR) })
		c.do(p, func() { p.Read(0, 4*ps) })
		c.do(p, func() { p.Punch(r[0], r[1]) })
		clear(want[r[0] : r[0]+r[1]])
		for _, drop := range []bool{false, true} {
			if drop {
				c.d[0].m.DropCache(c.h.Ops()[0].Output[1])
			}
			c.do(p, func() { p.Read(0, 4*ps) })
			if !bytes.Equal(p.Data, want) {
				t.Errorf("a punch of %d bytes at %d, pages dropped %v: the read differs", r[1], r[0], drop)
			}
		}
	}
}

// A link gives the file a second name, which stays when the first goes; a name that exists is EEXIST, a file that does not ENOENT.
func TestALinkIsASecondNameOfTheFile(t *testing.T) {
	c := newMounts(t, 1, 2, tier1)
	a, b := c.proc(0), c.proc(1)
	for _, s := range []struct {
		p    *sim.Process
		call func()
		want int32
	}{
		{a, func() { a.Create("t0", oCreatExcl) }, 0},
		{a, a.Close, 0},
		{b, func() { b.Link("t0", "l") }, 0},
		{a, func() { a.Link("t0", "l") }, 17},
		{a, func() { a.Link("t1", "m") }, 2},
		{a, func() { a.Unlink("t0") }, 0},
		{a, func() { a.Open("l", oRDWR) }, 0},
	} {
		c.s.Advance(c.s.Time() + 1)
		s.call()
		if c.pump(); s.p.Busy() || s.p.Errno != s.want {
			t.Fatalf("busy %v, errno %d, want %d", s.p.Busy(), s.p.Errno, s.want)
		}
	}
	ops := c.h.Ops()
	if made, linked, opened := ops[0].Output[1], ops[2].Output[1], ops[len(ops)-1].Output[1]; linked != made || opened != made {
		t.Errorf("the file is inode %d, linked as %d and opened by its second name as %d", made, linked, opened)
	}
}
