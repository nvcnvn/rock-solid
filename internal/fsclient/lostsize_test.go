package fsclient

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// refused sends op through fh, whose flush of ino's buffered writes the devices refuse for want
// of room, and is the request's unique.
func (h *mount) refused(op fuseproto.Opcode, ino, fh uint64) uint64 {
	h.t.Helper()
	h.held = true
	u := h.sync(op, ino, fh)
	if len(h.chunks) != 1 {
		h.t.Fatalf("%v sent %d chunk writes", op, len(h.chunks))
	}
	h.held = false
	h.m.ChunkDone(&h.ctx, &chunkstore.Completion{Token: h.chunks[0].Token, Status: chunkstore.StatusNoSpace, Buf: core.NoBuf}, &h.out)
	h.chunks = nil
	h.serve()
	return u
}

// getattrSize is the size a GETATTR of ino answers.
func (h *mount) getattrSize(ino uint64) uint64 {
	h.t.Helper()
	_, _, a, err := fuseproto.DecodeAttrOut(h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})))
	if err != nil {
		h.t.Fatal(err)
	}
	return a.Size
}

// A read the kernel answers from its cache up to a READ that fails for a loss returns the pages
// it copied, with no error; the next read from there fails EIO, and the handle's close still
// reports the loss, once.
//  1. A file of two committed pages; process r opens it and reads both into the kernel's cache.
//  2. r copies 64 bytes of the first page to the second, which drops the second page from the
//     cache; the copy is buffered, and r reads the first page, so the kernel trusts the
//     attributes it fetched. The daemon crashes, and its successor adopts r's handle, Lost.
//  3. r reads both pages, then from the second, then closes.
func TestAReadCutAtALossReportsTheLossNext(t *testing.T) {
	h := newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	both := words(1, 0, 2*sim.PageSize)
	first := both[:sim.PageSize]
	h.ok(h.write(ino, fh, 0, both))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	hist := sim.NewHistory(sim.New(1, sim.DefaultSettings()), 16)
	k := sim.Linux6_12.Mount(func() core.Tick { return 0 }, hist)
	h.kernel(k, -1)
	r := k.Process(0)
	r.Open("f", 2)
	h.kernel(k, -1)
	r.Read(0, 2*sim.PageSize)
	h.kernel(k, -1)
	r.CopyRange(0, sim.PageSize, 64)
	h.kernel(k, -1)
	if r.Errno != 0 {
		t.Fatalf("the copy failed errno %d", r.Errno)
	}
	r.Read(0, 8)
	h.kernel(k, -1)
	h.successor(h.m.Handles(nil), nil)

	r.Read(0, 2*sim.PageSize)
	h.kernel(k, -1)
	ops := hist.Ops()
	if op := ops[len(ops)-1]; r.Busy() || op.Output[0] != 0 || !bytes.Equal(r.Data, first) || !hist.StoppedShort(len(ops)-1) {
		t.Fatalf("the read across the lost page returned errno %d and %d bytes, stopped short %v; want the cached page's", op.Output[0], len(r.Data), hist.StoppedShort(len(ops)-1))
	}
	r.Read(sim.PageSize, sim.PageSize)
	h.kernel(k, -1)
	r.Close()
	h.kernel(k, -1)
	ops = hist.Ops()
	rd, cl := ops[len(ops)-2], ops[len(ops)-1]
	if rd.Output[0] != uint64(EIO) || cl.Output[0] != uint64(EIO) {
		t.Fatalf("the read from the cut returned errno %d and the close errno %d, want EIO for both", rd.Output[0], cl.Output[0])
	}
}

// A refused flush loses its bytes and the size they reached: the writer's close fails ENOSPC and the file ends
// where its stored bytes do, so that a handle on another node, which nobody tells of the loss, reads no zeros for
// them. A later handle on the node reads the same once its fsync failed too.
func TestARefusedFlushEndsTheFileAtItsStoredBytes(t *testing.T) {
	h := newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("kept")))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.ok(h.write(ino, fh, 4, []byte("lost")))
	h.errno(h.refused(fuseproto.OpFlush, ino, fh), ENOSPC)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
	if a := h.attr(ino); a.Size != 4 {
		t.Fatalf("the failed close committed size %d, want the stored 4", a.Size)
	}
	want, later := []byte("kept"), h.open(ino).Fh
	h.errno(h.sync(fuseproto.OpFsync, ino, later), ENOSPC)
	if got := h.read(ino, later, 0, 16); !bytes.Equal(got, want) {
		t.Fatalf("a later handle on the node read %q", got)
	}
	b := otherNode(h)
	if got := b.read(ino, b.open(ino).Fh, 0, 16); !bytes.Equal(got, want) {
		t.Fatalf("a handle on another node read %q", got)
	}
}

// A successor adopting a handle whose extending write a crash lost from the buffer answers
// GETATTR with the committed size, fails a READ through the handle EIO, and its fsync EIO once.
func TestAnAdoptedLossShowsTheCommittedSize(t *testing.T) {
	h := newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("before")))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.ok(h.write(ino, fh, 6, []byte("after")))
	h.successor(h.m.Handles(nil), nil)
	if size := h.getattrSize(ino); size != 6 {
		t.Fatalf("the successor answered size %d, want the committed 6", size)
	}
	if errno, data := h.reply(h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Size: 11})); errno != int32(EIO) {
		t.Fatalf("a READ through the Lost handle answered errno %d, %q", errno, data)
	}
	h.errno(h.sync(fuseproto.OpFsync, ino, fh), EIO)
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
}

// A new session drops the kernel's attributes of a file with an extending write buffered, answers
// GETATTR with the committed size, and fails every request through the old handle EIO.
func TestANewSessionShowsTheCommittedSize(t *testing.T) {
	h := newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("before")))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.ok(h.write(ino, fh, 6, []byte("after")))
	h.replies = nil
	h.m.SetSession(8, &h.out)
	h.serve()
	if !h.invalidated(ino) {
		t.Fatal("the new session kept the kernel's attributes of the file")
	}
	if size := h.getattrSize(ino); size != 6 {
		t.Fatalf("the new session answered size %d, want the committed 6", size)
	}
	for _, rq := range []fuseproto.Request{
		{Opcode: fuseproto.OpRead, Size: 11},
		{Opcode: fuseproto.OpWrite, Offset: 11, Size: 1, Data: []byte("x")},
		{Opcode: fuseproto.OpFsync},
		{Opcode: fuseproto.OpFlush},
		{Opcode: fuseproto.OpFsync},
	} {
		rq.NodeID, rq.Fh = ino, fh
		h.errno(h.send(rq), EIO)
	}
}

// Planted, a READ through a handle holding a loss answered empty, short of the size, with no
// error, rather than failing: the copying adoption run's close-to-open check, which excuses a short
// read through such a handle only where the kernel cut it at a failed READ, catches it.
func TestALostReadAnsweredShortFailsTheAdoptionRun(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	if !seeds.Catch(t, &budget, 20, seeds.For(23, 60), func(seed uint64) (bool, error) {
		run := func(wide bool) (bool, error) {
			r := newFSRun(t, seed, plants{lostReadShort: true})
			r.adopting, r.writeBack, r.wideLossExcuse = true, true, wide
			r.copies()
			r.inv.Only(invCloseToOpen)
			return breaks(r.run(), invCloseToOpen)
		}
		caught, err := run(false)
		if !caught {
			return false, err
		}
		wide, _ := run(true)
		return !wide, err
	}) {
		t.Errorf("the scan from seed 20 broke no %q", invCloseToOpen)
	}
}

// A copy whose bytes a crash or a refused flush lost is never read back as the bytes before it
// through its writer's handle, though a handle opened since read the committed bytes: the read
// returns the copied bytes or fails with the loss's error (issue #193).
//  1. A file of two committed pages; process a opens it and copies 64 bytes of page 0 to page 1,
//     which the daemon buffers.
//  2. The daemon crashes and its successor adopts a's handle, Lost, or the devices refuse the
//     copy's flush.
//  3. Process b opens the file and reads both pages.
//  4. a reads the copy's range back.
func TestALostCopyIsNotReadBackThroughAnotherHandlesPages(t *testing.T) {
	for i := range 2 * len(sim.Supported) {
		kernel, crash := sim.Supported[i/2], i%2 == 0
		h := newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, words(1, 0, 2*sim.PageSize)))
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		hist := sim.NewHistory(sim.New(1, sim.DefaultSettings()), 16)
		k := kernel.Mount(func() core.Tick { return 0 }, hist)
		h.kernel(k, -1)
		a, b := k.Process(0), k.Process(1)
		a.Open("f", 2)
		h.kernel(k, -1)
		a.CopyRange(0, sim.PageSize, 64)
		h.kernel(k, -1)
		if a.Errno != 0 {
			t.Fatalf("the copy failed errno %d", a.Errno)
		}
		lost := EIO
		if crash {
			h.successor(h.m.Handles(nil), nil)
		} else {
			lost = ENOSPC
			h.errno(h.refused(fuseproto.OpFsync, ino, fh), lost)
		}
		b.Open("f", 0)
		h.kernel(k, -1)
		if crash {
			b.Fsync()
			h.kernel(k, -1)
			if b.Errno != int32(lost) {
				t.Fatalf("%s: the fsync of the handle opened since returned errno %d, want %d", kernel.Name, b.Errno, lost)
			}
		}
		b.Read(0, 2*sim.PageSize)
		h.kernel(k, -1)
		if b.Errno != 0 || !bytes.Equal(b.Data, words(1, 0, 2*sim.PageSize)) {
			t.Fatalf("%s, crash %v: the handle opened since read errno %d, %d bytes, want the committed pages", kernel.Name, crash, b.Errno, len(b.Data))
		}

		a.Read(sim.PageSize, 64)
		h.kernel(k, -1)
		if a.Errno != int32(lost) && !bytes.Equal(a.Data, words(1, 0, 64)) {
			t.Fatalf("%s, crash %v: a read back through the lost handle returned errno %d, %d bytes, the copy's %v; want its bytes or errno %d",
				kernel.Name, crash, a.Errno, len(a.Data), bytes.Equal(a.Data, words(1, 0, 64)), lost)
		}
	}
}

// A write through a handle opened direct while a loss is untold reaches the daemon past the page
// cache, which keeps the pages it held of the file on a kernel that drops none at a direct write
// (before 6.6): a read on the node once the window ends returns the write's bytes, not those pages.
// The window here is a new session's, which leaves the file's attributes as they were, so the
// opens keep the cache and the window's end, the fenced handle's release, commits nothing.
func TestADirectWriteInALossWindowIsReadBackOnItsNode(t *testing.T) {
	for _, kernel := range append(slices.Clone(sim.Supported), sim.Older...) {
		h := newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, words(1, 0, 2*sim.PageSize)))
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
		hist := sim.NewHistory(sim.New(1, sim.DefaultSettings()), 16)
		k := kernel.Mount(func() core.Tick { return 0 }, hist)
		h.kernel(k, -1)
		r, w, v := k.Process(0), k.Process(1), k.Process(2)
		r.Open("f", 0)
		h.kernel(k, -1)
		r.Read(0, sim.PageSize)
		h.kernel(k, -1)
		w.Open("f", 2)
		h.kernel(k, -1)
		w.Write(sim.PageSize, words(3, 0, 64))
		h.kernel(k, -1)
		h.m.SetSession(8, &h.out)
		h.serve()
		h.deliver(k)
		h.kernel(k, -1)
		r.Close()
		h.kernel(k, -1)
		v.Open("f", 2)
		h.kernel(k, -1)
		v.Write(0, words(2, 0, 64))
		h.kernel(k, -1)
		if v.Errno != 0 {
			t.Fatalf("%s: the write in the window failed errno %d", kernel.Name, v.Errno)
		}
		w.Fsync()
		h.kernel(k, -1)
		w.Close()
		h.kernel(k, -1)
		h.serve()
		h.deliver(k)
		h.kernel(k, -1)
		r.Open("f", 0)
		h.kernel(k, -1)
		r.Read(0, 64)
		h.kernel(k, -1)
		if r.Errno != 0 || !bytes.Equal(r.Data, words(2, 0, 64)) {
			t.Errorf("%s: a read once the window ended, over a write through a direct handle that returned before it: errno %d, the write's bytes %v",
				kernel.Name, r.Errno, bytes.Equal(r.Data, words(2, 0, 64)))
		}
	}
}
