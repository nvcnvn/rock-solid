package fsclient

import (
	"bytes"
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

// A read the kernel answers from its cache up to a READ that fails for a refused flush returns
// the pages it copied, with no error; the next read from there fails ENOSPC, and the handle's close
// still reports the loss, once.
//  1. A file of one committed page; process r opens it.
//  2. A write into a second page is buffered, and the devices refuse its flush.
//  3. Process q opens the file and reads the first page into the kernel's cache.
//  4. r reads both pages, then from the second, then closes.
func TestAReadCutAtARefusedFlushReportsTheLossNext(t *testing.T) {
	h := newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	first := words(1, 0, sim.PageSize)
	h.ok(h.write(ino, fh, 0, first))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	hist := sim.NewHistory(sim.New(1, sim.DefaultSettings()), 16)
	k := sim.NewMount(func() core.Tick { return 0 }, hist)
	h.kernel(k, -1)
	r, q := k.Process(0), k.Process(1)
	r.Open("f", 0)
	h.kernel(k, -1)
	h.ok(h.write(ino, fh, sim.PageSize, words(1, sim.PageSize, 64)))
	h.errno(h.refused(fuseproto.OpFsync, ino, fh), ENOSPC)
	q.Open("f", 0)
	h.kernel(k, -1)
	q.Read(0, sim.PageSize)
	h.kernel(k, -1)
	if !bytes.Equal(q.Data, first) {
		t.Fatalf("q's read got %d bytes", len(q.Data))
	}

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
	if rd.Output[0] != uint64(ENOSPC) || cl.Output[0] != uint64(ENOSPC) {
		t.Fatalf("the read from the cut returned errno %d and the close errno %d, want ENOSPC for both", rd.Output[0], cl.Output[0])
	}
}

// A refused flush loses its bytes but not the size the writer's acknowledged writes reached: the
// writer's close fails ENOSPC and commits that size, and a later handle on the node and one on
// another node read the lost range as zeros, with no error.
func TestARefusedFlushCommitsTheLostRangeAsZeros(t *testing.T) {
	h := newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("kept")))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.ok(h.write(ino, fh, 4, []byte("lost")))
	h.errno(h.refused(fuseproto.OpFlush, ino, fh), ENOSPC)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
	if a := h.attr(ino); a.Size != 8 {
		t.Fatalf("the failed close committed size %d, want the acknowledged 8", a.Size)
	}
	want := []byte("kept\x00\x00\x00\x00")
	if got := h.read(ino, h.open(ino).Fh, 0, 16); !bytes.Equal(got, want) {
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
	if !seeds.Catch(t, &budget, 7, seeds.For(51, 60), func(seed uint64) (bool, error) {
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
		t.Errorf("the scan from seed 7 broke no %q", invCloseToOpen)
	}
}
