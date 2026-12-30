package fsclient

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// mtime is the mtime a GETATTR of ino answers, in nanoseconds.
func (h *mount) mtime(ino uint64) int64 {
	h.t.Helper()
	_, _, a, err := fuseproto.DecodeAttrOut(h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})))
	if err != nil {
		h.t.Fatal(err)
	}
	return int64(a.Mtime)*1e9 + int64(a.MtimeNsec)
}

// changedElsewhere has another node move ino's stored mtime, and a GETATTR show it to the kernel,
// which drops its pages of the file.
func (h *mount) changedElsewhere(ino uint64) {
	h.t.Helper()
	a := h.attr(ino)
	a.Mtime += 1e9
	h.setAttr(ino, a)
	h.mtime(ino)
}

// rw sends a READ, then a WRITE, of n bytes at off.
func (h *mount) rw(ino, fh, off, n uint64) {
	h.t.Helper()
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Offset: off, Size: uint32(n)}))
	h.ok(h.write(ino, fh, off, words(9, int64(off), int(n))))
}

// reported reports that a GETATTR of ino shows an mtime past the stored one.
func (h *mount) reported(ino uint64) bool {
	h.t.Helper()
	return h.mtime(ino) > h.attr(ino).Mtime
}

// A file whose pages no reply could have dropped keeps its mtime across a read-modify-write: a
// created file, extended by the node's own write, whose GETATTR shows the size the kernel set.
func TestAFileNoReplyCouldDropKeepsItsMtimeAcrossAReadModifyWrite(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
	h.mtime(ino)
	h.rw(ino, fh, 0, 64)
	if h.reported(ino) {
		t.Fatal("a write over a read of a file no reply could drop moved its mtime")
	}
}

// A WRITE over bytes a READ asked for since a GETATTR showed the kernel a new mtime shows a new
// mtime, each time; the close commits none lower than one shown, here past the writer's clock,
// as another node's clock ahead of it set the stored one.
func TestAWriteOverBytesReadSinceAPageDropMovesItsMtime(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	a := h.attr(ino)
	a.Mtime = h.now + 1e12
	h.setAttr(ino, a)
	h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
	h.changedElsewhere(ino)
	moved := h.mtime(ino)
	for range 2 {
		h.rw(ino, fh, 0, 64)
		if m := h.mtime(ino); m <= moved {
			t.Fatalf("a write over a read since a page drop showed mtime %d after %d", m, moved)
		} else {
			moved = m
		}
	}
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	if a := h.attr(ino); a.Mtime < moved {
		t.Fatalf("the close committed mtime %d below the %d it showed", a.Mtime, moved)
	}
}

// An open answered without keep_cache drops the kernel's pages: a WRITE over a READ after it
// shows a new mtime.
func TestAWriteOverAReadAfterAnOpenWithoutKeepCacheMovesItsMtime(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	a := h.attr(ino)
	a.Mtime += 1e9
	h.setAttr(ino, a)
	if o := h.open(ino); o.Flags&fuseproto.OpenKeepCache != 0 {
		t.Fatal("the open after another node's change kept the cache")
	}
	h.rw(ino, fh, 0, 64)
	if !h.reported(ino) {
		t.Fatal("a write over a read after an open without keep_cache left the mtime")
	}
}

// A LOOKUP showing the kernel a new mtime drops its pages: a WRITE over a READ after it shows a
// new mtime.
func TestAWriteOverAReadAfterALookupShowingANewMtimeMovesIt(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	a := h.attr(ino)
	a.Mtime += 1e9
	h.setAttr(ino, a)
	h.ok(h.lookup(meta.RootInode, "f"))
	h.rw(ino, fh, 0, 64)
	if !h.reported(ino) {
		t.Fatal("a write over a read after a lookup showing a new mtime left the mtime")
	}
}

// fiveReads are READ ranges whose two closest, [1024, 1088) and [1120, 1152), the fifth joins.
var fiveReads = [][2]uint64{{2048, 2112}, {0, 64}, {1120, 1152}, {512, 576}, {1024, 1088}}

// A write-through WRITE shows a new mtime only over bytes the READs since the previous one asked
// for, counted as up to four disjoint ranges, the two closest joined past that.
func TestAWriteThroughWRITEMovesTheMtimeOnlyOverTheReadsSinceThePrevious(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 4096)))
	h.changedElsewhere(ino)
	shown := h.mtime(ino)
	for _, c := range []struct {
		reads    [][2]uint64
		off, end uint64
		moves    bool
	}{
		{[][2]uint64{{0, 128}}, 64, 128, true},
		{nil, 0, 32, false},
		{[][2]uint64{{0, 64}, {128, 192}}, 64, 128, false},
		{[][2]uint64{{0, 64}, {32, 96}, {128, 192}}, 80, 96, true},
		{[][2]uint64{{0, 64}, {32, 96}, {512, 576}, {1024, 1088}, {2048, 2112}}, 128, 192, false},
		{fiveReads, 1088, 1120, true},
		{fiveReads, 64, 128, false},
		{fiveReads, 2048, 2056, true},
	} {
		for _, r := range c.reads {
			h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Offset: r[0], Size: uint32(r[1] - r[0])}))
		}
		h.ok(h.write(ino, fh, c.off, words(2, int64(c.off), int(c.end-c.off))))
		if m := h.mtime(ino); (m != shown) != c.moves {
			t.Fatalf("after reads %v a write of [%d, %d) showed mtime %d after %d, want a new one %v", c.reads, c.off, c.end, m, shown, c.moves)
		} else {
			shown = m
		}
	}
}

// A writeback WRITE (FUSE_WRITE_CACHE, sent without the inode lock, from a shared writable mapping
// or a launder) of other bytes between a READ and the cached write()'s WRITE of the bytes it read
// leaves the READ counted.
func TestAWritebackWRITEOfOtherBytesKeepsAnEarlierRead(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 16384)))
	h.changedElsewhere(ino)
	before := h.mtime(ino)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Size: 64, PID: 2}))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Offset: 8192, Size: 64, Data: words(2, 8192, 64), OpFlags: fuseproto.WriteCache}))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Size: 64, Data: words(3, 0, 64), PID: 1}))
	if h.mtime(ino) == before {
		t.Fatal("the write over another thread's read left the mtime")
	}
}

// A WRITE after a WRITE with no READ between keeps the mtime: the rule costs the cache only after
// a read.
func TestAWriteWithNoReadSinceThePreviousKeepsTheMtime(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
	h.changedElsewhere(ino)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Size: 64, PID: 2}))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Size: 64, Data: words(2, 0, 64), PID: 1}))
	before := h.mtime(ino)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Size: 64, Data: words(3, 0, 64), PID: 1}))
	if h.mtime(ino) != before {
		t.Fatal("a write with no read since the previous moved the mtime")
	}
}

// A SETATTR of an mtime earlier than one the node reported is what stat shows: touch -d, cp -p,
// rsync -t and tar set it so.
func TestASetMtimeIsShownAfterAReportedOne(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
	h.changedElsewhere(ino)
	h.rw(ino, fh, 0, 64)
	if !h.reported(ino) {
		t.Fatal("the write over a read since a page drop left the mtime")
	}
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino,
		Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMtime, MtimeNsec: 500}}))
	if m := h.mtime(ino); m != 500 {
		t.Fatalf("stat shows mtime %d after it was set to 500", m)
	}
}

// Once a commit stores a reported mtime, an earlier one another node sets is what stat shows.
func TestAnMtimeSetElsewhereIsShownAfterAReportedOneCommitted(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
	h.changedElsewhere(ino)
	h.rw(ino, fh, 0, 64)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	a := h.attr(ino)
	a.Mtime = 500
	h.setAttr(ino, a)
	if m := h.mtime(ino); m != 500 {
		t.Fatalf("stat shows mtime %d after another node set it to 500", m)
	}
}

// A successor's first WRITE of a file it adopted shows a new mtime, as does a WRITE over a READ
// after it: the predecessor may have answered a READ over the bytes the WRITE carries since a
// reply that drops pages, and the kernel may drop them after.
func TestASuccessorsFirstWriteOfAnAdoptedFileMovesItsMtime(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	before := h.mtime(ino)
	h.m = New(h.m.cfg)
	h.m.left = meta.SessionLease
	h.m.nextFh = 1 << 40
	h.m.adopt([]Handle{{Fh: fh, Ino: ino}}, &h.out)
	h.ok(h.write(ino, fh, 0, words(2, 0, 64)))
	moved := h.mtime(ino)
	if moved == before {
		t.Fatal("the successor's first write left the mtime")
	}
	h.rw(ino, fh, 0, 64)
	if h.mtime(ino) == moved {
		t.Fatal("the successor's write over a read left the mtime")
	}
}

// A successor's first write of an adopted file moves its mtime whatever thread sends it: the
// predecessor's READs, and the threads that sent them, are unknown to it.
func TestASuccessorsFirstWriteOfAnAdoptedFileByAThreadMovesItsMtime(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	before := h.mtime(ino)
	h.m = New(h.m.cfg)
	h.m.left = meta.SessionLease
	h.m.nextFh = 1 << 40
	h.m.adopt([]Handle{{Fh: fh, Ino: ino}}, &h.out)
	data := words(2, 0, 64)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, PID: 1, Size: uint32(len(data)), Data: data}))
	if h.mtime(ino) == before {
		t.Fatal("thread 1's first write after the adoption left the mtime")
	}
}

// A successor never shows a lower mtime than its predecessor showed.
func TestASuccessorShowsNoMtimeBelowItsPredecessors(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.changedElsewhere(ino)
	h.rw(ino, fh, 0, 64)
	shown := h.mtime(ino)
	h.m = New(h.m.cfg)
	h.m.left = meta.SessionLease
	h.m.nextFh = 1 << 40
	h.m.adopt([]Handle{{Fh: fh, Ino: ino, Wrote: true}}, &h.out)
	if m := h.mtime(ino); m < shown {
		t.Fatalf("the successor shows mtime %d below the %d its predecessor showed", m, shown)
	}
}

// A WRITE refused EIO, its handle's session left, shows no new mtime over the bytes read.
func TestARefusedWRITEOverReadBytesKeepsTheMtime(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
	h.changedElsewhere(ino)
	h.m.SetSession(8, &Output{})
	fh2 := h.open(ino).Fh
	h.errno(h.sync(fuseproto.OpFsync, ino, fh2), EIO)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh2, Size: 64}))
	before := h.mtime(ino)
	h.errno(h.write(ino, fh, 0, words(2, 0, 64)), EIO)
	if m := h.mtime(ino); m != before {
		t.Fatalf("a refused write showed mtime %d after %d", m, before)
	}
}

// A truncate that sets no mtime stores none below one shown: here past the writer's clock, as
// another node's clock ahead of it set the stored one.
func TestATruncateStoresNoMtimeBelowAShownOne(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	a := h.attr(ino)
	a.Mtime = h.now + 1e12
	h.setAttr(ino, a)
	h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
	h.changedElsewhere(ino)
	h.rw(ino, fh, 0, 64)
	h.rw(ino, fh, 0, 64)
	shown := h.mtime(ino)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 32}}))
	if a := h.attr(ino); a.Mtime < shown {
		t.Fatalf("the truncate stored mtime %d below the %d shown", a.Mtime, shown)
	}
}

// The first open of a file the kernel looked up afresh drops no pages, as it holds none: a WRITE
// over a READ after it keeps the mtime.
func TestAWriteOverAReadAfterTheFirstOpenSinceALookupKeepsTheMtime(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
	h.send(fuseproto.Request{Opcode: fuseproto.OpForget, NodeID: ino, NLookup: 1})
	h.ok(h.lookup(meta.RootInode, "f"))
	fh = h.open(ino).Fh
	h.rw(ino, fh, 0, 64)
	if h.reported(ino) {
		t.Fatal("a write over a read after the first open since a lookup moved the mtime")
	}
}

// pagedFile makes file "f" of pages pages another node wrote, and a sim kernel over the mount.
func pagedFile(t *testing.T, pages int) (*mount, *sim.Mount, uint64) {
	return pagedFileOn(t, Config{}, pages)
}

func pagedFileOn(t *testing.T, cfg Config, pages int) (*mount, *sim.Mount, uint64) {
	h := newMount(t, cfg)
	ino, _ := h.create(meta.RootInode, "f")
	h.data[ino] = words(1, 0, pages*sim.PageSize)
	a := h.attr(ino)
	a.Size, a.Mtime = uint64(pages*sim.PageSize), a.Mtime+1e9
	h.setAttr(ino, a)
	k := sim.NewMount(func() core.Tick { return 0 }, sim.NewHistory(sim.New(1, sim.DefaultSettings()), 16))
	h.kernel(k, -1)
	return h, k, ino
}

// markedFile is pagedFile opened for writing by w and reading by r, and then by another process
// after another node's change, an open whose answer drops the kernel's pages.
func markedFile(t *testing.T, pages int) (h *mount, k *sim.Mount, w, r *sim.Process) {
	h, k, ino := pagedFile(t, pages)
	w, r = k.Process(1), k.Process(2)
	w.Open("f", 2)
	r.Open("f", 0)
	h.kernel(k, -1)
	a := h.attr(ino)
	a.Mtime += 1e9
	h.setAttr(ino, a)
	k.Process(3).Open("f", 0)
	h.kernel(k, -1)
	return h, k, w, r
}

// A WRITE of bytes no READ asked for keeps the readers' cache: a reader of pages 0-2 and 4-7 of a
// marked file misses none of them again after a write of page 3 it never read.
func TestAWriteOfBytesNoReadAskedForKeepsTheReadersCache(t *testing.T) {
	h, k, w, r := markedFile(t, 8)
	h.noPID = true
	off := int64(3 * sim.PageSize)
	for i := range 3 {
		h.kreads = 0
		for pg := range 8 {
			if pg != 3 {
				r.Read(int64(pg*sim.PageSize), 8)
				h.kernel(k, -1)
			}
		}
		w.Write(off, words(uint64(10+i), off, 8))
		h.kernel(k, -1)
		if i > 0 && h.kreads > 0 {
			t.Fatalf("round %d: the reader read %d pages again after a write of a page it never read", i, h.kreads)
		}
	}
}

// A thread's read-modify-write of a page of a marked file keeps the page cached: only a READ from
// another thread than the writer's can fall in the writer's fill window.
func TestAReadModifyWriteOfAMarkedFileKeepsItsPageCached(t *testing.T) {
	h, k, p, _ := markedFile(t, 8)
	off := int64(3 * sim.PageSize)
	for i := range 3 {
		h.kreads = 0
		p.Read(off, 8)
		h.kernel(k, -1)
		p.Write(off, words(uint64(10+i), off, 8))
		h.kernel(k, -1)
		if i > 0 && h.kreads > 0 {
			t.Fatalf("round %d: the writer's read of its own page went to the daemon %d times", i, h.kreads)
		}
	}
}

// Ranges two threads read count against a write by either once joined, by an overlap or as a
// fifth range joining the two closest.
func TestReadsOfTwoThreadsJoinedCountForBoth(t *testing.T) {
	var s span
	s.add(0, 8, 1)
	s.add(4, 12, 2)
	for _, pid := range []uint32{1, 2} {
		if !s.overlaps(0, 4, pid) {
			t.Fatalf("a write by thread %d skips overlapping reads of both threads", pid)
		}
	}
	s = span{}
	for i := range uint64(4) {
		s.add(i*100, i*100+8, 1)
	}
	s.add(350, 400, 2)
	if !s.overlaps(350, 400, 1) {
		t.Fatal("a write skips reads that a fifth range joined to another thread's")
	}
}

// A lock carries another node's write whatever the nodes' clocks: a node shows the kernel an mtime
// past the stored one, its clock ahead, for a write over a page read since a drop; another node,
// its clock behind, writes the counter page the kernel holds and commits an mtime no later than
// the one shown. A process that then takes the lock and reads the counter reads that write.
func TestALockCarriesWritesPastTheNodesOwnMtime(t *testing.T) {
	h, k, w, r := markedFile(t, 2)
	ino := h.m.handles[r.Fh()].ino
	r.Read(0, 2*sim.PageSize)
	h.kernel(k, -1)
	w.Write(sim.PageSize, words(7, sim.PageSize, 64))
	h.kernel(k, -1)
	r.Read(0, 8)
	h.kernel(k, -1)
	if !h.reported(ino) {
		t.Fatal("the write over a page read since a drop showed no mtime past the stored one")
	}
	copy(h.data[ino], words(8, 0, 8))
	a := h.attr(ino)
	a.Mtime++
	h.setAttr(ino, a)
	r.Lock(true)
	h.kernel(k, -1)
	r.Read(0, 8)
	h.kernel(k, -1)
	if want := words(8, 0, 8); !bytes.Equal(r.Data, want) {
		t.Fatalf("the read under the lock returned %x, not the counter %x the other node committed before the grant", r.Data, want)
	}
}

// A lock carries another node's write past this node's own commit: a node shows the kernel an mtime
// past the stored one; another node, its clock behind, writes the counter page the kernel holds and
// commits an mtime below the one shown; this node then commits its own write, having fetched
// nothing since. A process that then takes the lock and reads the counter reads the other's write.
func TestALockCarriesAWriteThisNodesCommitLandedOn(t *testing.T) {
	for _, commit := range []struct {
		name string
		req  fuseproto.Request
	}{
		{"fsync", fuseproto.Request{Opcode: fuseproto.OpFsync}},
		{"close", fuseproto.Request{Opcode: fuseproto.OpFlush}},
	} {
		t.Run(commit.name, func(t *testing.T) {
			h, k, w, r := markedFile(t, 2)
			ino := h.m.handles[r.Fh()].ino
			r.Read(0, 2*sim.PageSize)
			h.kernel(k, -1)
			h.now += 5e9
			w.Write(sim.PageSize, words(7, sim.PageSize, 64))
			h.kernel(k, -1)
			r.Read(0, 8)
			h.kernel(k, -1)
			copy(h.data[ino], words(8, 0, 8))
			a := h.attr(ino)
			a.Mtime++
			h.setAttr(ino, a)
			shown := h.mtime(ino)
			commit.req.NodeID, commit.req.Fh = ino, w.Fh()
			h.ok(h.send(commit.req))
			if m := h.attr(ino).Mtime; m <= shown {
				t.Fatalf("the commit stored mtime %d, the kernel shown %d", m, shown)
			}
			r.Lock(true)
			h.kernel(k, -1)
			r.Read(0, 8)
			h.kernel(k, -1)
			if want := words(8, 0, 8); !bytes.Equal(r.Data, want) {
				t.Fatalf("the read under the lock returned %x, not the counter %x the other node committed before the grant", r.Data, want)
			}
		})
	}
}

// A read whose GETATTR the kernel resent to the mount's successor sees another node's close after
// a resume: the resume drops the file's attributes, so the kernel discards that GETATTR's answer,
// which showed the new mtime, and the read must not serve the page it cached before the close.
func TestAReadOnAResentGetattrAcrossAResumeServesNoStalePage(t *testing.T) {
	h, k, p, old, fresh := resentGetattrResumed(t)
	rs := h.reads
	h.reads = nil
	for _, rd := range rs {
		h.answerRead(rd)
	}
	h.serve()
	h.deliver(k)
	h.kernel(k, -1)
	if p.Busy() || p.Errno == 0 && !bytes.Equal(p.Data, fresh) {
		t.Fatalf("the read across the resume served the old page: %v, errno %d, busy %v", bytes.Equal(p.Data, old), p.Errno, p.Busy())
	}
}

// cachedPage brings a mount and its kernel, whose clock is now, to an open file whose page, old, process p read and the
// kernel caches; closes has another node close fresh into it.
func cachedPage(t *testing.T) (h *mount, k *sim.Mount, p *sim.Process, now *core.Tick, old, fresh []byte, closes func()) {
	old, fresh, now = bytes.Repeat([]byte{1}, sim.PageSize), bytes.Repeat([]byte{2}, sim.PageSize), new(core.Tick)
	h = newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, old))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh})
	k = sim.NewMount(func() core.Tick { return *now }, sim.NewHistory(sim.New(1, sim.DefaultSettings()), 16))
	h.m.left = meta.SessionLease
	h.kernel(k, -1)
	p = k.Process(0)
	p.Open("f", 0)
	h.kernel(k, -1)
	p.Read(0, sim.PageSize)
	h.kernel(k, -1)
	if p.Busy() || !bytes.Equal(p.Data, old) {
		t.Fatalf("the first read gave %d bytes, busy %v", len(p.Data), p.Busy())
	}
	return h, k, p, now, old, fresh, func() {
		h.data[ino] = fresh
		a := h.attr(ino)
		a.Mtime += 1e9
		h.setAttr(ino, a)
	}
}

// resentGetattrResumed brings a mount to a read waiting on a GETATTR the kernel resent to the
// mount's successor after another node closed new bytes into the file, the successor holding that
// GETATTR's fetch, and the successor resumed from a stop, its drop written to the kernel.
func resentGetattrResumed(t *testing.T) (h *mount, k *sim.Mount, p *sim.Process, old, fresh []byte) {
	h, k, p, now, old, fresh, closes := cachedPage(t)
	closes()
	*now = 2 * cacheTime
	p.Read(0, sim.PageSize)
	if _, ok := k.Read(); !ok {
		t.Fatal("the read after the attributes expired sent no GETATTR")
	}
	if err := k.Write(fuseproto.AppendResend(nil)); err != nil {
		t.Fatal(err)
	}
	fr, ok := k.Read()
	var rq fuseproto.Request
	if err := fuseproto.Decode(fr, &rq); !ok || err != nil || rq.Opcode != fuseproto.OpGetattr {
		t.Fatalf("the kernel resent %v, %v", rq.Opcode, err)
	}
	h.held = true
	h.m.Request(&h.ctx, h.now, &rq, &h.out)
	h.serve()
	h.held = false
	var mo MountOutput
	(&Mount{m: h.m}).Resumed(&core.Context{}, &mo)
	for b := mo.Replies; len(b) > 0; b = b[binary.LittleEndian.Uint32(b):] {
		if err := k.Write(b[:binary.LittleEndian.Uint32(b)]); err != nil {
			t.Fatal(err)
		}
	}
	return h, k, p, old, fresh
}

// A read waiting on a resent GETATTR across a resume serves no stale page when the daemon that
// resumed crashes before answering it: its successor, handed the GETATTR resent again, cannot
// know the resume dropped the file, yet the kernel discards its answer all the same.
func TestAReadAcrossAResumeAndASecondCrashServesNoStalePage(t *testing.T) {
	h, k, p, old, fresh := resentGetattrResumed(t)
	handles := h.m.Handles(nil)
	h.reads = nil
	h.m = New(h.m.cfg)
	h.m.left = meta.SessionLease
	h.m.nextFh = 1 << 40
	h.m.adopt(handles, &h.out)
	h.serve()
	h.replies = h.replies[:0]
	if err := k.Write(fuseproto.AppendResend(nil)); err != nil {
		t.Fatal(err)
	}
	h.kernel(k, -1)
	if p.Busy() || p.Errno == 0 && !bytes.Equal(p.Data, fresh) {
		t.Fatalf("the read across the resume and the second crash served the old page: %v, errno %d, busy %v", bytes.Equal(p.Data, old), p.Errno, p.Busy())
	}
}

// A read's GETATTR waits in the kernel's queue, unread, as the daemon answers another's, so the kernel trusts the file's
// attributes again; the daemon crashes, and its successor reads the waiting one, which the kernel does not mark resent. The host
// then sleeps past the lease and another node closes new bytes into the file. No read after the resume serves the old page: the
// request the successor holds does not show that the kernel holds no attributes.
func TestAGetattrUnreadAtACrashKeepsNoStalePageAcrossAResume(t *testing.T) {
	h, k, p, now, old, fresh, closes := cachedPage(t)
	q, later := k.Process(1), k.Process(2)
	for _, o := range []*sim.Process{q, later} {
		o.Open("f", 0)
		h.kernel(k, -1)
	}
	*now = 2 * cacheTime
	p.Read(0, sim.PageSize)
	answered, _ := k.Read()
	q.Read(0, sim.PageSize)
	h.frame(k, answered)
	if p.Busy() || !q.Busy() {
		t.Fatalf("the answered read is busy %v, the one unread at the crash %v", p.Busy(), q.Busy())
	}
	g := NewMount(Config{Volume: vol, Pool: 1, Mount: 1, SlotLimit: 1 << 20}, 1)
	g.Resume(7, 9, fuseproto.Params{}, h.m.Handles(nil), nil, 0)
	var out MountOutput
	ctx := &core.Context{Now: 1, Pool: sim.NewPool(64<<20, 1<<16)}
	unread, _ := k.Read()
	if err := g.Request(ctx, 0, unread, &out); err != nil {
		t.Fatal(err)
	}
	g.SetSession(ctx, 7, meta.SessionLease, &out)
	closes()
	g.Resumed(&core.Context{}, &out)
	for b := out.Replies; len(b) > 0; b = b[binary.LittleEndian.Uint32(b):] {
		if err := k.Write(b[:binary.LittleEndian.Uint32(b)]); err != nil {
			t.Fatal(err)
		}
	}
	h.m = New(h.m.cfg)
	h.m.left = meta.SessionLease
	h.m.nextFh = 1 << 40
	h.m.adopt(g.Handles(nil), &h.out)
	h.serve()
	h.replies = h.replies[:0]
	later.Read(0, sim.PageSize)
	h.frame(k, unread)
	h.kernel(k, -1)
	for i, r := range []*sim.Process{q, later} {
		if r.Busy() || r.Errno == 0 && !bytes.Equal(r.Data, fresh) {
			t.Errorf("read %d after the resume served the old page: %v, errno %d, busy %v", i, bytes.Equal(r.Data, old), r.Errno, r.Busy())
		}
	}
	if later.Errno != 0 {
		t.Errorf("the read begun after the resume failed with errno %d", later.Errno)
	}
}

// A read's GETATTR is in hand as an open's answer gives the file's attributes, which the kernel then trusts; the host sleeps past
// the lease and another node closes new bytes into the file. The resume's drop makes the kernel discard that GETATTR's answer, so
// the read must fail rather than go on with the old page, and no later read may serve it. Nor may one after a stat in hand (here a
// mapped read's) when the readers' handles are from a session the mount has left and the kernel gave up the file's last lookup and
// open under this one, as after a fence.
func TestAReadInHandAsAnOpenGaveAttributesServesNoStalePageAcrossAResume(t *testing.T) {
	for _, fenced := range []bool{false, true} {
		h, k, p, now, old, fresh, closes := cachedPage(t)
		q, opener := k.Process(1), k.Process(2)
		q.Open("f", 0)
		h.kernel(k, -1)
		if fenced {
			hs := h.m.Handles(nil)
			for i := range hs {
				hs[i].Fenced = true
			}
			h.m = New(h.m.cfg)
			h.m.left = meta.SessionLease
			h.m.nextFh = 1 << 40
			h.m.adopt(hs, &h.out)
			h.serve()
			h.replies = h.replies[:0]
		}
		*now = 2 * cacheTime
		reads := []*sim.Process{p, q}
		if fenced {
			reads = reads[:1]
			q.MapRead(0, sim.PageSize)
		} else {
			q.Read(0, sim.PageSize)
		}
		fr, _ := k.Read()
		h.held = true
		h.frame(k, fr)
		h.held = false
		rs := h.reads
		h.reads = nil
		opener.Open("f", 0)
		h.kernel(k, -1)
		if fenced {
			ino := h.m.handles[opener.Fh()].ino
			opener.Read(0, sim.PageSize)
			h.kernel(k, -1)
			opener.Close()
			h.kernel(k, -1)
			h.send(fuseproto.Request{Opcode: fuseproto.OpForget, NodeID: ino, NLookup: 1 << 20})
		}
		closes()
		var out MountOutput
		(&Mount{m: h.m}).Resumed(&core.Context{}, &out)
		for b := out.Replies; len(b) > 0; b = b[binary.LittleEndian.Uint32(b):] {
			if err := k.Write(b[:binary.LittleEndian.Uint32(b)]); err != nil {
				t.Fatal(err)
			}
		}
		p.Read(0, sim.PageSize)
		for _, rd := range rs {
			h.answerRead(rd)
		}
		h.serve()
		h.deliver(k)
		h.kernel(k, -1)
		for i, r := range reads {
			if len(rs) == 0 || r.Busy() || r.Errno == 0 && !bytes.Equal(r.Data, fresh) {
				t.Errorf("fenced %v: read %d served the old page: %v, errno %d, busy %v, %d fetches held", fenced, i, bytes.Equal(r.Data, old), r.Errno, r.Busy(), len(rs))
			}
		}
	}
}

// crashedResume caches a page of a file at the kernel, has another node close new bytes into it
// while the host sleeps, and has the daemon resume and crash after its state, before its drop, or,
// if beforeState, before that state. At now = at a successor under session takes the state,
// holding what the kernel sent by then, its first pass written to the kernel, and its machine
// serves the rest; the kernel reads the file again before the successor once its timeout ran out
// by then, else after its first pass. It returns the read and the page before and after the close.
func crashedResume(t *testing.T, at core.Tick, session uint64, beforeState bool) (p *sim.Process, old, fresh []byte) {
	h, k, p, now, old, fresh, closes := cachedPage(t)
	closes()
	handles := h.m.Handles(nil)
	var cut MountOutput
	(&Mount{m: h.m}).Resumed(&core.Context{}, &cut)
	if !beforeState {
		handles = h.m.Handles(nil)
	}
	if len(handles) != 1 || len(cut.Replies) == 0 {
		t.Fatalf("the state lists %+v, the resume dropped %x", handles, cut.Replies)
	}
	*now = at
	if at > cacheTime {
		p.Read(0, sim.PageSize)
	}
	ctx := &core.Context{Now: 1, Pool: sim.NewPool(64<<20, 1<<16), Slept: core.ResumeThreshold}
	g := NewMount(Config{Volume: vol, Pool: 1, Mount: 1, SlotLimit: 1 << 20}, 1)
	g.Resume(7, 9, fuseproto.Params{}, handles, nil, 0)
	g.ResumeSleep(Sleep{Known: true})
	var out MountOutput
	var sent [][]byte
	for fr, ok := k.Read(); ok; fr, ok = k.Read() {
		sent = append(sent, fr)
		if err := g.Request(ctx, 0, fr, &out); err != nil {
			t.Fatal(err)
		}
	}
	g.SetSession(ctx, session, meta.SessionLease, &out)
	for b := out.Replies; len(b) > 0; b = b[binary.LittleEndian.Uint32(b):] {
		if err := k.Write(b[:binary.LittleEndian.Uint32(b)]); err != nil {
			t.Fatal(err)
		}
	}
	h.m = New(h.m.cfg)
	h.m.left = meta.SessionLease
	h.m.nextFh = 1 << 40
	h.m.adopt(g.Handles(nil), &h.out)
	h.serve()
	h.replies = h.replies[:0]
	if at <= cacheTime {
		p.Read(0, sim.PageSize)
	}
	for _, fr := range sent {
		h.frame(k, fr)
	}
	h.kernel(k, -1)
	return p, old, fresh
}

// A successor whose predecessor's state carries a Sleep the host has slept past, which starts
// while the kernel still trusts what the crashed daemon's resume dropped, drops it again, so the
// kernel's next read fetches the attributes and serves no page from before another node's close
// (issue #296).
func TestASuccessorWithinTheTimeoutServesNoStalePage(t *testing.T) {
	p, old, fresh := crashedResume(t, cacheTime/2, 7, false)
	if p.Busy() || p.Errno == 0 && !bytes.Equal(p.Data, fresh) {
		t.Fatalf("the read served the old page: %v, errno %d, busy %v", bytes.Equal(p.Data, old), p.Errno, p.Busy())
	}
}

// Once the timeout ran out the read sends a fresh GETATTR, which the successor holds as it takes
// the state, unable to tell it from one its predecessor left unread. Its drop then makes the kernel
// discard that GETATTR's answer, though it showed the close: the read must fail rather than go on
// with the page cached before.
func TestASuccessorServesNoStalePageToAFreshGetattrItHolds(t *testing.T) {
	p, old, fresh := crashedResume(t, 2*cacheTime, 7, false)
	if p.Busy() || p.Errno == 0 && !bytes.Equal(p.Data, fresh) {
		t.Fatalf("the read served the old page: %v, errno %d, busy %v", bytes.Equal(p.Data, old), p.Errno, p.Busy())
	}
}

// A suspend past the lease gets the session fenced, so the successor takes a new one and adopts
// every handle Fenced. The kernel still trusts what the crashed resume dropped, and serves its
// cached page without asking: the successor must drop a fenced handle's file too.
func TestAFencedSuccessorDropsTheAttributesAResumeCrashedBeforeDropping(t *testing.T) {
	p, old, fresh := crashedResume(t, cacheTime/2, 8, false)
	if p.Busy() || p.Errno == 0 && !bytes.Equal(p.Data, fresh) {
		t.Fatalf("the read served the old page: %v, errno %d, busy %v", bytes.Equal(p.Data, old), p.Errno, p.Busy())
	}
}

// A crash in the resume's pass before its state leaves the state written before the suspend, whose
// Sleep the host has slept past all the same, so the successor drops what the kernel trusts.
func TestASuccessorOfACrashBeforeTheResumesStateServesNoStalePage(t *testing.T) {
	p, old, fresh := crashedResume(t, cacheTime/2, 7, true)
	if p.Busy() || p.Errno == 0 && !bytes.Equal(p.Data, fresh) {
		t.Fatalf("the read served the old page: %v, errno %d, busy %v", bytes.Equal(p.Data, old), p.Errno, p.Busy())
	}
}

// A successor of a host that slept not since its predecessor's state drops nothing, so a resent
// read's revalidation it holds is answered, not failed, across a plain restart.
func TestASuccessorOfNoSuspendDropsNothing(t *testing.T) {
	ctx := &core.Context{Now: 1, Pool: sim.NewPool(64<<20, 1<<16), Slept: 5_000_000, Marker: 2}
	g := NewMount(Config{Volume: vol, Pool: 1, Mount: 1, SlotLimit: 1 << 20}, 1)
	g.Resume(7, 9, fuseproto.Params{}, []Handle{{Fh: 3, Ino: 6}}, nil, 0)
	g.ResumeSleep(Sleep{Slept: 5_000_000 - core.ResumeThreshold + 1, Marker: 2, Known: true})
	var out MountOutput
	g.SetSession(ctx, 7, meta.SessionLease, &out)
	if len(out.Replies) != 0 || g.Sleep() != (Sleep{Slept: 5_000_000 - core.ResumeThreshold + 1, Marker: 2, Known: true}) {
		t.Fatalf("replies %x, sleep %+v", out.Replies, g.Sleep())
	}
	g = NewMount(Config{Volume: vol, Pool: 1, Mount: 1, SlotLimit: 1 << 20}, 1)
	g.Resume(7, 9, fuseproto.Params{}, []Handle{{Fh: 3, Ino: 6}}, nil, 0)
	g.ResumeSleep(Sleep{Slept: 5_000_000, Marker: 1, Known: true})
	g.SetSession(ctx, 7, meta.SessionLease, &out)
	if want := fuseproto.AppendInvalInode(nil, 6, -1, 0); !bytes.Equal(out.Replies, want) {
		t.Fatalf("after a VMClock disruption the successor replied %x, not the drop %x", out.Replies, want)
	}
}

// A read after a write() on the same node returns its bytes though the daemon restarts between them:
//   - the write's page 1 leaves the cache in its fill window, and another process's read puts the
//     old bytes back;
//   - the WRITE is answered, and the daemon crashes before the kernel fetches the attributes that
//     carry the mtime the WRITE moved;
//   - a successor adopts the handles, and the other process reads page 1 again.
func TestAReadAfterAWriteWhosePageLeftTheCacheReturnsItAcrossARestart(t *testing.T) {
	for _, restarts := range []int{0, 1, 2} {
		h, k, _, _, o, want := writeWhosePageLeftTheCache(t, false)
		for range restarts {
			handles := h.m.Handles(nil)
			h.restart()
			h.m.nextFh = 1 << 40
			h.m.adopt(handles, &h.out)
			h.serve()
		}
		o.Read(sim.PageSize, 8)
		h.kernel(k, -1)
		if o.Busy() || o.Errno != 0 || !bytes.Equal(o.Data, want[:8]) {
			t.Errorf("%d restarts: a read after the node's write returned %x (errno %d, busy %v) over it, want its %x", restarts, o.Data, o.Errno, o.Busy(), want[:8])
		}
	}
}

// Each successor shows an mtime the kernel was not shown before, whether the stored one is behind the
// node's clock or ahead of it, and that of a file whose writes are committed moves by about 1 ms at
// most, so make and rsync see next to no change of a file nobody wrote.
func TestEachSuccessorShowsANewMtime(t *testing.T) {
	for _, ahead := range []int64{0, 1e12} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
		a := h.attr(ino)
		a.Mtime += ahead
		h.setAttr(ino, a)
		h.mtime(ino)
		h.rw(ino, fh, 0, 64)
		inc := uint64(1)
		restart := func() int64 {
			h.now += 1234567
			handles := h.m.Handles(nil)
			h.restart()
			inc++
			h.m.nextFh, h.m.inc = 1<<40, inc
			h.m.adopt(handles, &h.out)
			h.serve()
			return h.mtime(ino)
		}
		seen := map[int64]bool{h.mtime(ino): true}
		for i := range 3 {
			m := restart()
			if seen[m] || m <= h.attr(ino).Mtime {
				t.Errorf("stored %d ahead: successor %d shows mtime %d, shown before or not past the stored %d", ahead, i+1, m, h.attr(ino).Mtime)
			}
			seen[m] = true
		}
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: fh}))
		for i := range 3 {
			m, stored := restart(), h.attr(ino).Mtime
			if seen[m] || m < stored+2 || m > stored+2+1<<20 {
				t.Errorf("stored %d ahead: successor %d shows a file with no uncommitted write %d ns past the stored mtime", ahead, i+1, m-stored)
			}
			seen[m] = true
		}
	}
}

// A successor's first write of an adopted file moves its mtime though the stored one is ahead of
// the node's clock, which the successor does not know until it reads the attributes.
func TestASuccessorsFirstWriteMovesAnMtimeAheadOfItsClock(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	a := h.attr(ino)
	a.Mtime += 1e12
	h.setAttr(ino, a)
	before := h.mtime(ino)
	h.restart()
	h.m.nextFh = 1 << 40
	h.m.adopt([]Handle{{Fh: fh, Ino: ino}}, &h.out)
	h.ok(h.write(ino, fh, 0, words(2, 0, 64)))
	if h.mtime(ino) == before {
		t.Fatal("the successor's first write left the mtime")
	}
}

// A successor whose first attributes of an adopted file a drain brings shows an mtime its
// predecessor, which took its own from a drain too, did not.
func TestASuccessorWhoseFirstAttributesADrainBringsShowsANewMtime(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
	h.ok(h.sync(fuseproto.OpFlush, ino, fh))
	h.ok(h.write(ino, fh, 0, words(2, 0, 64)))
	seen := map[int64]bool{h.mtime(ino): true}
	for i := range 3 {
		h.now, h.ctx.Now = h.now+1234567, h.ctx.Now+1234
		hs := h.m.Handles(nil)
		h.restart()
		h.m.nextFh = 1 << 40
		h.m.adopt(hs, &h.out)
		h.m.Drain(&h.ctx, &meta.DrainAsk{Term: uint64(i + 1), ID: 1, Volume: vol, Inode: ino}, &h.out)
		h.serve()
		m := h.mtime(ino)
		if seen[m] {
			t.Errorf("successor %d shows mtime %d, shown before", i+1, m)
		}
		seen[m] = true
	}
}

// A mode of 0 says that the node holds no attributes: chmod 000 leaves the file type.
func TestAChmodToNothingStoresNoModeOfZero(t *testing.T) {
	h := newMount(t, Config{})
	ino, _ := h.create(meta.RootInode, "f")
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode}}))
	if got := h.attr(ino).Mode; got != meta.ModeFile {
		t.Errorf("mode %o stored", got)
	}
	if got := h.m.node(ino).attr.Mode; got != meta.ModeFile {
		t.Errorf("mode %o held", got)
	}
}
