package fsclient

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A handle open before the loss (cached) that is told first, by its fsync, reads the committed
// bytes into the page cache; the still-untold writer's read then takes them (issue #193's hole for
// handles opened before the loss).
func TestReview193AHandleToldFirstFillsTheLostPages(t *testing.T) {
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
		b.Open("f", 0)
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
		b.Fsync()
		h.kernel(k, -1)
		if b.Errno != int32(lost) {
			t.Fatalf("b's fsync returned errno %d, want %d", b.Errno, lost)
		}
		b.Read(0, 2*sim.PageSize)
		h.kernel(k, -1)
		a.Read(sim.PageSize, 64)
		h.kernel(k, -1)
		if a.Errno != int32(lost) && !bytes.Equal(a.Data, words(1, 0, 64)) {
			t.Errorf("%s, crash %v: b's fsync errno, then a read back through the lost handle returned errno %d, %d bytes, the copy's %v; want its bytes or errno %d",
				kernel.Name, crash, a.Errno, len(a.Data), bytes.Equal(a.Data, words(1, 0, 64)), lost)
		}
	}
}

// After a new session, a handle opened under it is cached and reads the committed bytes into the
// page cache; a read through the old session's handle, whose every request fails EIO, then takes
// them without a request (the author's open question).
func TestReview193ANewSessionsHandleFillsTheFencedHandlesPages(t *testing.T) {
	for _, kernel := range sim.Supported {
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
		h.m.SetSession(8, &h.out)
		h.serve()
		h.deliver(k)
		h.kernel(k, -1)
		b.Open("f", 0)
		h.kernel(k, -1)
		b.Read(0, 2*sim.PageSize)
		h.kernel(k, -1)
		a.Read(sim.PageSize, 64)
		h.kernel(k, -1)
		if a.Errno != int32(EIO) && !bytes.Equal(a.Data, words(1, 0, 64)) {
			t.Errorf("%s: a read back through the fenced handle returned errno %d, %d bytes, the copy's %v; want its bytes or EIO",
				kernel.Name, a.Errno, len(a.Data), bytes.Equal(a.Data, words(1, 0, 64)))
		}
	}
}

// Every open while a handle is yet to be told of a loss is direct, the second too, and the first
// open once an fsync of each told it is cached (catches the flag cleared early or never).
func TestReview193EveryOpenInTheWindowIsDirectAndTheNextCached(t *testing.T) {
	h := newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("before")))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.ok(h.write(ino, fh, 6, []byte("after")))
	h.successor(h.m.Handles(nil), nil)
	var untold []uint64
	for i := range 3 {
		o := h.open(ino)
		if o.Flags&fuseproto.OpenDirectIO == 0 {
			t.Fatalf("open %d while a handle is untold answered flags %#x, want direct I/O", i, o.Flags)
		}
		if i < 2 {
			untold = append(untold, o.Fh)
		}
		if i == 1 {
			h.errno(h.sync(fuseproto.OpFsync, ino, fh), EIO)
		}
	}
	for _, fh := range untold {
		h.errno(h.sync(fuseproto.OpFsync, ino, fh), EIO)
	}
	if o := h.open(ino); o.Flags&fuseproto.OpenDirectIO != 0 {
		t.Fatalf("an open once each handle was told answered flags %#x, want cached", o.Flags)
	}
}
