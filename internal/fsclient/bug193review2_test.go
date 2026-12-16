package fsclient

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A reader that opened after the loss (direct) reads the committed bytes after a daemon restart
// too: the successor adopts its handle as direct, which the kernel still holds it, so its READs
// fill no page and are answered, not failed EIO until the writer fsyncs or closes.
func TestReview2193AReaderOpenedInTheWindowReadsAfterARestart(t *testing.T) {
	h := newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	committed := words(1, 0, 2*sim.PageSize)
	h.ok(h.write(ino, fh, 0, committed))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	hist := sim.NewHistory(sim.New(1, sim.DefaultSettings()), 16)
	k := sim.Linux6_12.Mount(func() core.Tick { return 0 }, hist)
	h.kernel(k, -1)
	w, r := k.Process(0), k.Process(1)
	w.Open("f", 2)
	h.kernel(k, -1)
	w.CopyRange(0, sim.PageSize, 64)
	h.kernel(k, -1)
	h.errno(h.refused(fuseproto.OpFsync, ino, fh), ENOSPC)

	r.Open("f", 0)
	h.kernel(k, -1)
	r.Read(0, 2*sim.PageSize)
	h.kernel(k, -1)
	if r.Errno != 0 || !bytes.Equal(r.Data, committed) {
		t.Fatalf("before the restart the reader got errno %d, %d bytes", r.Errno, len(r.Data))
	}
	h.successor(h.m.Handles(nil), nil)
	for i := range 3 {
		r.Read(0, 2*sim.PageSize)
		h.kernel(k, -1)
		if r.Errno != 0 || !bytes.Equal(r.Data, committed) {
			t.Fatalf("read %d after the restart, through a handle opened after the loss that the kernel holds direct: errno %d, %d bytes", i, r.Errno, len(r.Data))
		}
	}
	w.Read(sim.PageSize, 64)
	h.kernel(k, -1)
	if w.Errno != int32(EIO) {
		t.Fatalf("the writer's read back of its lost copy: errno %d, %d bytes", w.Errno, len(w.Data))
	}
}

// A reader open before the loss that is told (its fsync) fails EIO on every read until the writer
// tells too; reopening reads the committed bytes (direct).
func TestReview2193AToldReaderFailsUntilTheWriterTellsAndAReopenReads(t *testing.T) {
	h := newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	committed := words(1, 0, 2*sim.PageSize)
	h.ok(h.write(ino, fh, 0, committed))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	hist := sim.NewHistory(sim.New(1, sim.DefaultSettings()), 16)
	k := sim.Linux6_12.Mount(func() core.Tick { return 0 }, hist)
	h.kernel(k, -1)
	w, r, q := k.Process(0), k.Process(1), k.Process(2)
	r.Open("f", 0)
	h.kernel(k, -1)
	w.Open("f", 2)
	h.kernel(k, -1)
	w.CopyRange(0, sim.PageSize, 64)
	h.kernel(k, -1)
	h.errno(h.refused(fuseproto.OpFsync, ino, fh), ENOSPC)
	r.Fsync()
	h.kernel(k, -1)
	if r.Errno != int32(ENOSPC) {
		t.Fatalf("the reader's fsync errno %d", r.Errno)
	}
	for i := range 3 {
		r.Read(0, 64)
		h.kernel(k, -1)
		if r.Errno != int32(EIO) {
			t.Fatalf("the told reader's read %d while the writer is untold: errno %d", i, r.Errno)
		}
	}
	q.Open("f", 0)
	h.kernel(k, -1)
	q.Read(0, 64)
	h.kernel(k, -1)
	if q.Errno != 0 || !bytes.Equal(q.Data, committed[:64]) {
		t.Fatalf("a reopen's read: errno %d, %d bytes", q.Errno, len(q.Data))
	}
	w.Close()
	h.kernel(k, -1)
	r.Read(0, 64)
	h.kernel(k, -1)
	if r.Errno != 0 || !bytes.Equal(r.Data, committed[:64]) {
		t.Fatalf("once the writer closed, the told reader's read: errno %d, %d bytes", r.Errno, len(r.Data))
	}
}

// A loss on one file leaves a cached read of another file of the node answered.
func TestReview2193ALossOnOneFileLeavesAnotherFilesReads(t *testing.T) {
	h := newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, sim.PageSize)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	ino2, fh2 := h.create(meta.RootInode, "g")
	h.ok(h.write(ino2, fh2, 0, words(2, 0, sim.PageSize)))
	h.ok(h.sync(fuseproto.OpFsync, ino2, fh2))
	hist := sim.NewHistory(sim.New(1, sim.DefaultSettings()), 16)
	k := sim.Linux6_12.Mount(func() core.Tick { return 0 }, hist)
	h.kernel(k, -1)
	w, r := k.Process(0), k.Process(1)
	r.Open("g", 0)
	h.kernel(k, -1)
	w.Open("f", 2)
	h.kernel(k, -1)
	w.CopyRange(0, 64, 64)
	h.kernel(k, -1)
	h.errno(h.refused(fuseproto.OpFsync, ino, fh), ENOSPC)
	r.Read(0, sim.PageSize)
	h.kernel(k, -1)
	if r.Errno != 0 || !bytes.Equal(r.Data, words(2, 0, sim.PageSize)) {
		t.Fatalf("a read of another file while f is lossy: errno %d, %d bytes", r.Errno, len(r.Data))
	}
}
