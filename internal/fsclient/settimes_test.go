package fsclient

import (
	"bytes"
	"math"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A truncate to the size the daemon last read still truncates what another node appended and
// closed since.
func TestATruncateToTheSizeHeldCutsAnotherNodesClosedAppend(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
	h.ok(h.sync(fuseproto.OpFlush, ino, fh))
	other := otherNode(h)
	other.entry(other.lookup(meta.RootInode, "f"))
	ofh := other.open(ino).Fh
	other.ok(other.write(ino, ofh, 64, words(2, 64, 64)))
	other.ok(other.sync(fuseproto.OpFlush, ino, ofh))

	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Fh: fh,
		Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize | fuseproto.AttrFh, Fh: fh, Size: 64}}))
	if got := other.getattrSize(ino); got != 64 {
		t.Errorf("the file is %d bytes after a truncate to 64 returned", got)
	}
}

// utimes sets ino's mtime by path, as utimensat does.
func utimes(ino uint64, nsec uint32) fuseproto.Request {
	return fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMtime, MtimeNsec: nsec}}
}

// The times a call sets after the last write stay through the close, whatever process set them and
// however the write is kept, and the size the write reached is there for other nodes by then.
func TestACloseAfterUtimesKeepsItsMtime(t *testing.T) {
	restart := func(h *mount) { h.successor(h.m.Handles(nil), h.m.Locks(nil)) }
	for _, c := range []struct {
		name          string
		cfg           Config
		before, after func(h *mount)
	}{
		{name: "written through"},
		{name: "buffered", cfg: Config{Grants: granted(0, 16), WriteBack: 1 << 20}},
		{name: "a restart before the close", after: restart},
		{name: "a restart before the utimes", before: func(h *mount) {
			h.ok(h.sync(fuseproto.OpFsync, h.m.held[0], h.m.files[0]))
			h.ok(h.write(h.m.held[0], h.m.files[0], 0, words(2, 0, 64)))
			restart(h)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newMount(t, c.cfg)
			ino, fh := h.create(meta.RootInode, "f")
			h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
			if c.before != nil {
				c.before(h)
			}
			h.ok(h.send(utimes(ino, 500)))
			if a := h.attr(ino); a.Size != 64 || a.Mtime != 500 {
				t.Errorf("size %d mtime %d after the utimes, 64 and 500 wanted", a.Size, a.Mtime)
			}
			if c.after != nil {
				c.after(h)
			}
			h.ok(h.sync(fuseproto.OpFlush, ino, fh))
			h.ok(h.sync(fuseproto.OpRelease, ino, fh))
			if a := h.attr(ino); a.Size != 64 || a.Mtime != 500 {
				t.Errorf("size %d mtime %d after the close, 64 and 500 wanted", a.Size, a.Mtime)
			}
			if !bytes.Equal(h.data[ino][:8], words(1, 0, 8)) && !bytes.Equal(h.data[ino][:8], words(2, 0, 8)) {
				t.Errorf("the store holds %x", h.data[ino][:8])
			}
		})
	}
}

// A write after the utimes moves the mtime to its own time at the close, one acknowledged while the
// utimes was in flight too.
func TestAWriteAfterUtimesMovesTheMtime(t *testing.T) {
	for _, during := range []bool{false, true} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
		if during {
			h.held = true
			u := h.send(utimes(ino, 500))
			for _, rd := range h.take() {
				h.answerRead(rd)
			}
			h.serve()
			w := h.write(ino, fh, 0, words(2, 0, 64))
			h.chunksLand()
			h.ok(w)
			s := h.takeSent()[0]
			h.held = false
			h.answerTxn(s)
			h.serve()
			h.ok(u)
		} else {
			h.ok(h.send(utimes(ino, 500)))
			h.ok(h.write(ino, fh, 0, words(2, 0, 64)))
		}
		h.ok(h.sync(fuseproto.OpFlush, ino, fh))
		if a := h.attr(ino); a.Mtime < 1e9 {
			t.Errorf("mtime %d after a write behind the utimes and its close (in flight: %v)", a.Mtime, during)
		}
	}
}

// A SETATTR of the mtime, alone or with a size, whose answer a crash lost, resent to the successor,
// still commits the writes before it: the close leaves its time, and the size it cut to.
func TestAResentUtimesKeepsItsMtime(t *testing.T) {
	for _, size := range []uint64{64, 32} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		h.ok(h.write(ino, fh, 0, words(2, 0, 64)))
		handles := h.m.Handles(nil)
		r := utimes(ino, 500)
		if size != 64 {
			r.Setattr.Valid |= fuseproto.AttrSize
			r.Setattr.Size = size
		}
		r.Unique = h.send(r)
		h.ok(r.Unique)
		h.successor(handles, nil)
		h.ok(h.resend(r))
		h.ok(h.sync(fuseproto.OpFlush, ino, fh))
		if a := h.attr(ino); a.Mtime != 500 || a.Size != size {
			t.Errorf("mtime %d and size %d after the close, 500 and %d set", a.Mtime, a.Size, size)
		}
	}
}

// touchTo sets ino's mtime by path to ns.
func touchTo(ino uint64, ns int64) fuseproto.Request {
	sec, nsec := split(ns)
	return fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMtime, Mtime: sec, MtimeNsec: nsec}}
}

// stores has h write value v of the counter in ino and close it.
func stores(h *mount, ino uint64, v uint64) {
	fh := h.open(ino).Fh
	h.ok(h.write(ino, fh, 0, words(v, 0, 8)))
	h.ok(h.sync(fuseproto.OpFlush, ino, fh))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
}

// setBack stores value v of the counter in ino as another node does that sets the mtime back after.
func setBack(h *mount, ino uint64, v uint64) {
	set, other := h.attr(ino).Mtime, otherNode(h)
	stores(other, ino, v)
	other.ok(other.send(touchTo(ino, set)))
}

// underLock is the counter r reads once its lock is granted.
func underLock(h *mount, k *sim.Mount, r *sim.Process) []byte {
	r.Lock(true)
	h.kernel(k, -1)
	r.Read(0, 8)
	h.kernel(k, -1)
	return r.Data
}

// Another node writes the counter and sets the mtime back, as rsync -t --inplace or touch -r does,
// again and again: each read under the lock returns the last, a stat between the locks sees the time the
// tool set, and a handle opened since costs no fetch a read.
func TestALockCarriesAWriteWhoseMtimeWasSetBack(t *testing.T) {
	h, k, _, r := markedFile(t, 2)
	ino := h.m.handles[r.Fh()].ino
	r.Read(0, 8)
	h.kernel(k, -1)
	set := h.attr(ino).Mtime
	stat := func() {
		if got := h.mtime(ino); got != set {
			t.Errorf("a stat shows mtime %d, %d stored", got, set)
		}
	}
	for v := range uint64(4) {
		setBack(h, ino, 8+v)
		if v%2 == 1 {
			stat()
		}
		if got, want := underLock(h, k, r), words(8+v, 0, 8); !bytes.Equal(got, want) {
			t.Fatalf("the read under the lock returned %x, not %x", got, want)
		}
		r.Lock(false)
		h.kernel(k, -1)
		stat()
	}
	for i, closes := range []bool{false, true} {
		setBack(h, ino, 20+uint64(i))
		p := k.Process(uint32(9 + i))
		p.Open("f", 0)
		h.kernel(k, -1)
		if closes {
			p.Close()
		} else {
			p.Read(0, 8)
		}
		h.kernel(k, -1)
		if h.m.nodes[ino].owed {
			t.Errorf("a handle whose open dropped the pages was used (closed: %v), and the node's reads still get no timeout", closes)
		}
		if got, want := underLock(h, k, r), words(20+uint64(i), 0, 8); !bytes.Equal(got, want) {
			t.Errorf("the old handle read %x under the lock, not %x", got, want)
		}
	}
}

// Planted setBackUnseen, and a grant that leaves the pages, a read under the lock returns the page from before such a write.
func TestAMtimeSetBackUnseenLeavesAnOldPageUnderTheLock(t *testing.T) {
	h, k, _, r := markedFile(t, 2)
	h.m.plant.setBackUnseen, h.m.plant.lockKeepsPages = true, true
	ino := h.m.handles[r.Fh()].ino
	r.Read(0, 8)
	h.kernel(k, -1)
	setBack(h, ino, 8)
	if got := underLock(h, k, r); bytes.Equal(got, words(8, 0, 8)) {
		t.Error("the planted bug went unseen")
	}
}

// A truncate by path whose answer a crash lost, resent to the successor, cuts nothing another
// node wrote since it took effect: that node saw the empty file and appended to it.
func TestAResentTruncateCutsNoRecordWrittenSinceItTookEffect(t *testing.T) {
	for _, wrote := range []bool{false, true} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		if wrote {
			h.ok(h.write(ino, fh, 0, words(2, 0, 64)))
		}
		handles := h.m.Handles(nil)
		r := fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino,
			Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize | fuseproto.AttrMtime | fuseproto.AttrMtimeNow}}
		r.Unique = h.send(r)
		h.ok(r.Unique)
		h.purgeNow(ino)

		other := otherNode(h)
		other.entry(other.lookup(meta.RootInode, "f"))
		ofh := other.open(ino).Fh
		if got := other.getattrSize(ino); got != 0 {
			t.Fatalf("size %d after the truncate", got)
		}
		other.ok(other.write(ino, ofh, 0, words(3, 0, 64)))
		other.ok(other.sync(fuseproto.OpFsync, ino, ofh))

		h.successor(handles, nil)
		h.ok(h.resend(r))
		if got := other.getattrSize(ino); got != 64 {
			t.Errorf("uncommitted write before the truncate %v: the file is %d bytes, the record fsynced after the truncate was 64", wrote, got)
		}
	}
}

// Another node writes the counter and closes, this node's daemon fetches the attributes for a
// getxattr, whose answer shows the kernel none, and the other node then sets the mtime back, or to
// 1 ns before, which the next mtime past it is: the read under the lock still returns the write.
func TestALockCarriesAWriteWhoseMtimeWasSetBackAfterAFetchTheKernelNeverSaw(t *testing.T) {
	for _, c := range []struct {
		fetched bool
		short   int64
	}{{false, 0}, {true, 0}, {false, 1}, {true, 1}} {
		h, k, _, r := markedFile(t, 2)
		ino := h.m.handles[r.Fh()].ino
		r.Read(0, 8)
		h.kernel(k, -1)
		set, other := h.attr(ino).Mtime, otherNode(h)
		stores(other, ino, 8)
		if c.fetched {
			h.ctx.Now += h.m.cacheFor() + 1
			h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpGetxattr, NodeID: ino, Name: []byte("user.x"), Size: 64}), ENODATA)
		}
		other.ok(other.send(touchTo(ino, set-c.short)))
		if got, want := underLock(h, k, r), words(8, 0, 8); !bytes.Equal(got, want) {
			t.Errorf("fetched between %v, set %d ns short of the old time: the read under the lock returned %x, not %x", c.fetched, c.short, got, want)
		}
	}
}

// Whatever both nodes do to the times after another node's write under its old mtime, and whatever
// this node's daemon and kernel were shown of it, in every order of three steps, the read under the lock
// returns the write.
func TestALockCarriesAHiddenWriteWhateverMovedTheTimesSince(t *testing.T) {
	steps := []struct {
		name string
		do   func(h, other *mount, r *sim.Process, ino uint64, set int64)
	}{
		{"another node's close", func(_, other *mount, _ *sim.Process, ino uint64, _ int64) { stores(other, ino, 8) }},
		{"another node's touch of the old time", func(_, other *mount, _ *sim.Process, ino uint64, set int64) { other.ok(other.send(touchTo(ino, set))) }},
		{"another node's touch of an earlier one", func(_, other *mount, _ *sim.Process, ino uint64, set int64) {
			other.ok(other.send(touchTo(ino, set-7)))
		}},
		{"a stat whose answer the kernel discards", func(h, _ *mount, _ *sim.Process, ino uint64, _ int64) { h.mtime(ino) }},
		{"a stat", func(_, _ *mount, r *sim.Process, _ uint64, _ int64) { r.Stat() }},
		{"a getxattr", func(h, _ *mount, _ *sim.Process, ino uint64, _ int64) {
			h.ctx.Now += h.m.cacheFor() + 1
			h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpGetxattr, NodeID: ino, Name: []byte("user.x"), Size: 64}), ENODATA)
		}},
		{"a touch of the old time", func(_, _ *mount, r *sim.Process, _ uint64, set int64) { r.Utimes(set) }},
		{"a touch of an earlier one", func(_, _ *mount, r *sim.Process, _ uint64, set int64) { r.Utimes(set - 7) }},
	}
	n := len(steps)
	for seq := range n * n * n {
		h, k, _, r := markedFile(t, 2)
		ino := h.m.handles[r.Fh()].ino
		r.Read(0, 8)
		h.kernel(k, -1)
		set := h.attr(ino).Mtime
		setBack(h, ino, 8)
		other := otherNode(h)
		order := []int{seq / n / n, seq / n % n, seq % n}
		for _, i := range order {
			steps[i].do(h, other, r, ino, set)
			h.kernel(k, -1)
		}
		if got := underLock(h, k, r); !bytes.Equal(got, words(8, 0, 8)) {
			t.Errorf("%s, %s, %s: the read under the lock returned %x", steps[order[0]].name, steps[order[1]].name, steps[order[2]].name, got)
		}
	}
}

// A change of the ctime alone, on either node, costs the readers of a cached file nothing: rounds of
// a stat and a read through a handle open since before it, once a drain dropped the kernel's
// attributes, find every page, and their attributes are cached again.
func TestAChangeOfTheCtimeAloneKeepsThePagesCached(t *testing.T) {
	xattr := func(ino uint64) fuseproto.Request {
		return fuseproto.Request{Opcode: fuseproto.OpSetxattr, NodeID: ino, Name: []byte("user.x"), Data: []byte("v")}
	}
	own := func(o fuseproto.Setattr) func(uint64) fuseproto.Request {
		return func(ino uint64) fuseproto.Request {
			return fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: o}
		}
	}
	for name, change := range map[string]func(ino uint64) fuseproto.Request{
		"chmod":    own(fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o660}),
		"chown":    own(fuseproto.Setattr{Valid: fuseproto.AttrUID | fuseproto.AttrGID, UID: 7, GID: 7}),
		"setxattr": xattr,
		"link": func(ino uint64) fuseproto.Request {
			return fuseproto.Request{Opcode: fuseproto.OpLink, NodeID: meta.RootInode, OldNodeID: ino, Name: []byte("g")}
		},
		"rename": func(uint64) fuseproto.Request {
			return fuseproto.Request{Opcode: fuseproto.OpRename, NodeID: meta.RootInode, NewDir: meta.RootInode, Name: []byte("f"), NewName: []byte("g")}
		},
	} {
		for _, here := range []bool{false, true} {
			h, k, _, r := markedFile(t, 8)
			ino := h.m.handles[r.Fh()].ino
			round := func() {
				r.Stat()
				h.kernel(k, -1)
				for pg := range 8 {
					r.Read(int64(pg*sim.PageSize), 8)
					h.kernel(k, -1)
				}
			}
			round()
			node := h
			if !here {
				node = otherNode(h)
			}
			node.ok(node.send(change(ino)))
			if err := k.Write(fuseproto.AppendInvalInode(nil, ino, -1, 0)); err != nil {
				t.Fatal(err)
			}
			h.kreads = 0
			for range 5 {
				round()
			}
			if h.kreads != 0 || h.m.nodes[ino].owed {
				t.Errorf("%s (this node's: %v): %d pages read again in 5 rounds, attributes uncached: %v", name, here, h.kreads, h.m.nodes[ino].owed)
			}
		}
	}
}

// As TestALockCarriesAWriteWhoseMtimeWasSetBack, each lock taken anew, of a file of any mtime, the
// epoch's and one before it too.
func TestALockCarriesAWriteWhoseMtimeWasSetBackToTheEpoch(t *testing.T) {
	for _, at := range []int64{0, 5e8, -1, -3e9} {
		h, k, _, r := markedFile(t, 2)
		ino := h.m.handles[r.Fh()].ino
		other := otherNode(h)
		other.ok(other.send(touchTo(ino, at)))
		r.Read(0, 8)
		h.kernel(k, -1)
		sets := func(v uint64) {
			stores(other, ino, v)
			other.ok(other.send(touchTo(ino, at)))
			if a := h.attr(ino); a.Mtime != at {
				t.Fatalf("stored mtime %d, not %d", a.Mtime, at)
			}
		}
		reads := func(v uint64) {
			t.Helper()
			if got, want := underLock(h, k, r), words(v, 0, 8); !bytes.Equal(got, want) {
				t.Errorf("mtime %d: the old handle read %x under the lock, not %x", at, got, want)
			}
			r.Lock(false)
			h.kernel(k, -1)
		}
		for i := range uint64(3) {
			sets(20 + i)
			p := k.Process(uint32(9 + i))
			p.Open("f", 0)
			h.kernel(k, -1)
			p.Read(0, 8)
			h.kernel(k, -1)
			if h.m.nodes[ino].owed {
				t.Errorf("mtime %d: a handle whose open dropped the pages was used, and the node's reads still get no timeout", at)
			}
			reads(20 + i)
			sets(40 + i)
			reads(40 + i)
		}
	}
}

// A file whose mtime is before 1970 shows it on the node that set it and on another.
func TestAnMtimeBefore1970IsShown(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("old")))
	h.ok(h.sync(fuseproto.OpFlush, ino, fh))
	b := otherNode(h)
	for i, m := range []*mount{h, b, h} {
		at := -int64(i+1) * 1e9
		m.ok(m.send(touchTo(ino, at)))
		for _, n := range []*mount{h, b} {
			if got := n.mtime(ino); got != at {
				t.Errorf("an mtime set to %d is shown as %d", at, got)
			}
		}
		// A chmod's answer moves none.
		m.ok(m.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o600}}))
		if got := m.mtime(ino); got != at {
			t.Errorf("after a chmod an mtime set to %d is shown as %d", at, got)
		}
	}
}

// A file's ctime moves forward at every change, also once a call set its mtime as far ahead as it can
// and the clock of the node that changes it is behind. The time shown is the largest a call sets.
func TestCtimeMovesForwardPastTheLargestMtimeACallSets(t *testing.T) {
	for _, sec := range []uint64{math.MaxInt64 / 1_000_000_000, math.MaxInt64} {
		h := newMount(t, Config{})
		ino, _ := h.create(meta.RootInode, "f")
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMtime, Mtime: sec, MtimeNsec: 999_999_999}}))
		if a := h.attr(ino); a.Mtime != maxTime {
			t.Errorf("an mtime of %d s is stored as %d, want %d", sec, a.Mtime, int64(maxTime))
		}
		for mode := range uint32(3) {
			was := h.attr(ino).Ctime
			h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: mode}}))
			if a := h.attr(ino); a.Ctime <= was {
				t.Errorf("mtime %d s, change %d: ctime went from %d to %d", sec, mode, was, a.Ctime)
			}
		}
	}
	if got := setTime(1<<63, 0); got > -9e18 {
		t.Errorf("the earliest time a call can name is stored as %d", got)
	}
}
