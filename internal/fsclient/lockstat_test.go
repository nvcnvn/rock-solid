package fsclient

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// statUnder has process owner of the node lock ino whole by kind, r stat it and read its mapping, and
// owner let go. It returns the counter r read and the mtime a stat is shown meanwhile.
func statUnder(h *mount, k *sim.Mount, r *sim.Process, owner uint64, flock bool) (got []byte, shown int64) {
	ino := h.m.handles[r.Fh()].ino
	lock := func(typ uint32) {
		h.replies = h.replies[:0]
		h.ok(h.send(lk(fuseproto.OpSetlk, ino, r.Fh(), owner, 0, wholeFile, typ, flock)))
		h.replies = slices.DeleteFunc(h.replies, func(b []byte) bool { return le.Uint64(b[8:]) != 0 })
		h.deliver(k)
	}
	lock(fuseproto.LockWrite)
	r.Stat()
	h.kernel(k, -1)
	r.MapRead(0, 8)
	h.kernel(k, -1)
	got, shown = bytes.Clone(r.Data), h.mtime(ino)
	_, _, a, err := fuseproto.DecodeAttrOut(h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})))
	if err != nil || int64(a.Ctime)*1e9+int64(a.CtimeNsec) < shown {
		h.t.Errorf("a stat under the lock shows a ctime of %d.%09d before the mtime %d: %v", a.Ctime, a.CtimeNsec, shown, err)
	}
	lock(fuseproto.LockUnlock)
	return got, shown
}

// hiddenWrites are the ways another node's write reaches this one with the mtime its kernel holds.
var hiddenWrites = []struct {
	name string
	do   func(h *mount, k *sim.Mount, w, r *sim.Process, v uint64)
}{
	{"the mtime set back", func(h *mount, _ *sim.Mount, _, r *sim.Process, v uint64) {
		setBack(h, h.m.handles[r.Fh()].ino, v)
	}},
	{"set back, then to what a stat under the lock showed", func(h *mount, k *sim.Mount, _, r *sim.Process, v uint64) {
		ino := h.m.handles[r.Fh()].ino
		setBack(h, ino, v+100)
		_, shown := statUnder(h, k, r, 70, false)
		other := otherNode(h)
		stores(other, ino, v)
		other.ok(other.send(touchTo(ino, shown)))
	}},
	{"a commit at the mtime shown for the node's own write", func(h *mount, k *sim.Mount, w, r *sim.Process, v uint64) {
		ino := h.m.handles[r.Fh()].ino
		h.ok(h.send(touchTo(ino, h.now+3600e9)))
		r.Read(0, 8)
		h.kernel(k, -1)
		w.Write(16, words(50, 16, 8))
		h.kernel(k, -1)
		r.Read(0, 8)
		h.kernel(k, -1)
		stores(otherNode(h), ino, v)
	}},
}

// A stat under the lock, as Python's mmap sizes a file by, drops the pages from before another node's
// write whose mtime this kernel holds already: a mapping made before it or after returns the write,
// whichever kind the lock is of and whichever process of the node holds it, time and again.
func TestAMappingAfterAStatUnderTheLockCarriesAHiddenWrite(t *testing.T) {
	for _, c := range hiddenWrites {
		for _, flock := range []bool{false, true} {
			h, k, w, r := markedFile(t, 1)
			r.Read(0, 8)
			h.kernel(k, -1)
			for v := range uint64(4) {
				c.do(h, k, w, r, 8+v)
				if got, _ := statUnder(h, k, r, 20+v, flock); !bytes.Equal(got, words(8+v, 0, 8)) {
					t.Fatalf("%s, flock %v: the mapping read %x after a stat under the lock, not %x", c.name, flock, got, words(8+v, 0, 8))
				}
			}
		}
	}
}

// Planted statUnderLockStored, and a grant that leaves the pages, the mapping returns the page from before each such write.
func TestAStatUnderTheLockShownTheStoredMtimeLeavesAnOldMappedPage(t *testing.T) {
	for _, c := range hiddenWrites {
		h, k, w, r := markedFile(t, 1)
		h.m.plant.statUnderLockStored, h.m.plant.lockKeepsPages = true, true
		r.Read(0, 8)
		h.kernel(k, -1)
		c.do(h, k, w, r, 8)
		if got, _ := statUnder(h, k, r, 20, false); bytes.Equal(got, words(8, 0, 8)) && c.name != hiddenWrites[1].name {
			t.Errorf("%s: the planted bug went unseen", c.name)
		}
	}
}

// Under no lock granted, one only waited for included, a stat sees the time another node's tool set, before
// the lock and after it, and what the kernel then holds under that time again is the last write: the unlock
// brings no old page back, and once an open dropped the pages, reads cost no fetch.
func TestAStatUnderNoLockSeesTheMtimeSetBack(t *testing.T) {
	h, k, _, r := markedFile(t, 1)
	ino := h.m.handles[r.Fh()].ino
	r.Read(0, 8)
	h.kernel(k, -1)
	set := h.attr(ino).Mtime
	exact := func(when string) {
		t.Helper()
		if got := h.mtime(ino); got != set {
			t.Errorf("%s a stat shows mtime %d, %d set", when, got, set)
		}
		r.Stat()
		h.kernel(k, -1)
	}
	setBack(h, ino, 8)
	exact("before the lock")
	g, gfh := h.create(meta.RootInode, "g")
	h.ok(h.send(lk(fuseproto.OpSetlk, g, gfh, 20, 0, wholeFile, fuseproto.LockWrite, false)))
	exact("while another file is locked")
	other := otherNode(h)
	ofh := other.open(ino).Fh
	other.ok(other.send(lk(fuseproto.OpSetlk, ino, ofh, 90, 0, wholeFile, fuseproto.LockWrite, false)))
	h.held = true
	h.send(lk(fuseproto.OpSetlkw, ino, r.Fh(), 20, 0, wholeFile, fuseproto.LockWrite, false))
	h.settle()
	stat := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
	h.settle()
	if _, _, a, err := fuseproto.DecodeAttrOut(h.ok(stat)); err != nil || int64(a.Mtime)*1e9+int64(a.MtimeNsec) != set {
		t.Errorf("while the lock is waited for a stat shows mtime %d.%09d, %d set", a.Mtime, a.MtimeNsec, set)
	}

	h, k, _, r = markedFile(t, 1)
	r.Read(0, 8)
	h.kernel(k, -1)
	set = h.attr(ino).Mtime
	setBack(h, ino, 8)
	if _, shown := statUnder(h, k, r, 20, false); shown == set || shown > set+1<<21 {
		t.Errorf("under the lock a stat shows mtime %d, not one just past the %d set", shown, set)
	}
	for range 2 {
		exact("after the unlock")
		r.MapRead(0, 8)
		h.kernel(k, -1)
		if !bytes.Equal(r.Data, words(8, 0, 8)) {
			t.Errorf("the mapping reads %x after the unlock, not the last write", r.Data)
		}
	}
	p := k.Process(9)
	p.Open("f", 0)
	h.kernel(k, -1)
	p.Read(0, 8)
	h.kernel(k, -1)
	if h.m.nodes[ino].owed {
		t.Error("reads are still owed an mtime once an open dropped the pages")
	}
}

// A kernel that was shown the time of the write before a tool set it back is shown, under the lock, one
// just past the time set, not one past the write's.
func TestAStatUnderTheLockStaysNearTheMtimeSetBack(t *testing.T) {
	h, k, _, r := markedFile(t, 1)
	ino := h.m.handles[r.Fh()].ino
	set := h.attr(ino).Mtime
	for v := range uint64(3) {
		r.Read(0, 8)
		h.kernel(k, -1)
		h.now += 60e9
		other := otherNode(h)
		stores(other, ino, 8+v)
		r.Stat()
		h.kernel(k, -1)
		r.Read(0, 8)
		h.kernel(k, -1)
		stores(other, ino, 20+v)
		other.ok(other.send(touchTo(ino, set)))
		got, shown := statUnder(h, k, r, 20, false)
		if !bytes.Equal(got, words(20+v, 0, 8)) {
			t.Fatalf("the mapping read %x after a stat under the lock, not %x", got, words(20+v, 0, 8))
		}
		if shown <= set || shown > set+1<<20 {
			t.Errorf("a stat under the lock shows %d ns past the mtime set", shown-set)
		}
	}
}

// A tool that sets the mtime under its own lock and checks it, as rsync and tar may, reads what it set,
// also where another node had hidden a write just before.
func TestAStatAfterUtimesUnderTheLockSeesTheMtimeSet(t *testing.T) {
	for _, back := range []int64{0, 5, 1e9} {
		h, k, _, r := markedFile(t, 1)
		ino := h.m.handles[r.Fh()].ino
		r.Read(0, 8)
		h.kernel(k, -1)
		set := h.attr(ino).Mtime - back
		setBack(h, ino, 8)
		r.Lock(true)
		h.kernel(k, -1)
		r.Stat()
		h.kernel(k, -1)
		r.Utimes(set)
		h.kernel(k, -1)
		for range 2 {
			if got := h.mtime(ino); got != set {
				t.Errorf("a stat shows mtime %d under the lock, %d set under it", got, set)
			}
			r.Stat()
			h.kernel(k, -1)
			r.MapRead(0, 8)
			h.kernel(k, -1)
			if !bytes.Equal(r.Data, words(8, 0, 8)) {
				t.Errorf("the mapping reads %x after the utimes, not the last write", r.Data)
			}
		}
	}
}

// farShown are the ways this node's kernel is shown a time over a millisecond past the date that other
// nodes then set, each of which is ahead of the clock the later writes are made by.
var farShown = map[string]func(h *mount, ino uint64) (date int64){
	"a date ahead of every clock": func(h *mount, ino uint64) int64 {
		date, other := h.now+3600e9, otherNode(h)
		other.ok(other.send(touchTo(ino, date+60e9)))
		return date
	},
	"a node's clock 100 ms ahead": func(h *mount, ino uint64) int64 {
		ahead := otherNode(h)
		ahead.now = max(h.now, h.attr(ino).Mtime) + 100e6
		stores(ahead, ino, 5)
		date := h.attr(ino).Mtime
		ahead.now += 5e6
		stores(ahead, ino, 6)
		return date
	},
}

// A kernel shown a far later time reads each write under the lock after a stat, whatever ns the stored
// mtime goes back and forth by from one to the next.
func TestAMappingUnderTheLockCarriesEachWriteAsTheMtimeGoesBackAndForth(t *testing.T) {
	for name, far := range farShown {
		h, k, _, r := markedFile(t, 1)
		ino := h.m.handles[r.Fh()].ino
		date := far(h, ino)
		statUnder(h, k, r, 70, false)
		other := otherNode(h)
		other.now = max(h.now, h.attr(ino).Ctime-90e6)
		for i, back := range []bool{true, false, true, true, true, false, false, true} {
			v := 8 + uint64(i)
			stores(other, ino, v)
			if back {
				other.ok(other.send(touchTo(ino, date)))
			}
			if got, shown := statUnder(h, k, r, 20+v, false); !bytes.Equal(got, words(v, 0, 8)) {
				t.Errorf("%s, write %d: the mapping read %x after a stat showed the date%+d, not %x", name, i, got, shown-date, words(v, 0, 8))
			}
		}
	}
}

// A daemon restarted since the kernel was shown a made-up mtime, whose own answers the kernel discarded, does
// not show that one again for the next write under the same date.
func TestAMappingUnderTheLockCarriesAHiddenWriteAfterARestart(t *testing.T) {
	h, k, _, r := markedFile(t, 1)
	ino := h.m.handles[r.Fh()].ino
	date := farShown["a date ahead of every clock"](h, ino)
	h.mtime(ino)
	other := otherNode(h)
	hide := func(v uint64) {
		stores(other, ino, v)
		other.ok(other.send(touchTo(ino, date)))
	}
	hide(8)
	statUnder(h, k, r, 20, false)
	h.crash()
	h.now += 7200e9
	h.mtime(ino)
	stores(h, ino, 9)
	h.mtime(ino)
	hide(10)
	if got, shown := statUnder(h, k, r, 21, false); !bytes.Equal(got, words(10, 0, 8)) {
		t.Errorf("the mapping read %x after a stat showed the date%+d, not %x", got, shown-date, words(10, 0, 8))
	}
	if n := h.m.nodes[ino]; !n.owed || n.reported-n.attr.Mtime <= 1<<20 {
		t.Errorf("reads are owed %v an mtime %d past the stored one", n.owed, n.reported-n.attr.Mtime)
	}
}

// A process that stats and reads the file in turn under the lock, after a write its kernel had to be
// shown, reads the page again once, not each round.
func TestAStatAndAReadInTurnUnderTheLockKeepThePages(t *testing.T) {
	h, k, _, r := markedFile(t, 1)
	r.Read(0, 8)
	h.kernel(k, -1)
	setBack(h, h.m.handles[r.Fh()].ino, 8)
	r.Lock(true)
	h.kernel(k, -1)
	h.kreads = 0
	for range 5 {
		r.Stat()
		h.kernel(k, -1)
		r.Read(0, 8)
		h.kernel(k, -1)
	}
	if h.kreads != 1 {
		t.Errorf("the page was read %d times in 5 rounds under the lock, not once", h.kreads)
	}
}
