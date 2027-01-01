package fsclient

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// The kernel answers lsattr, or file_getattr(2), with an OPEN, an IOCTL (ENOSYS, never the machine's) and a RELEASE of its own
// (fuse_fileattr_get, fs/fuse/ioctl.c), and drops no page for that OPEN. Another node closes, a process asks the flags through
// the handle it had, and one opens the file again through /proc/self/fd, which sends no LOOKUP.
func TestAnOpenAfterAFileattrReadsTheCloseBeforeIt(t *testing.T) {
	h, _, ino := pagedFile(t, 2)
	k := sim.NewMount(func() core.Tick { return h.ctx.Now }, sim.NewHistory(sim.New(1, sim.DefaultSettings()), 16))
	h.kernel(k, -1)
	old, again := k.Process(1), k.Process(2)
	old.Open("f", 0)
	h.kernel(k, -1)
	old.Read(0, 8)
	h.kernel(k, -1)
	counterElsewhere(h, ino)

	o := h.open(ino)
	if o.Flags&fuseproto.OpenKeepCache != 0 {
		t.Fatal("the fileattr's OPEN kept the cache")
	}
	h.release(ino, o.Fh)

	again.OpenInode(ino, 0)
	h.kernel(k, -1)
	again.Read(0, 8)
	h.kernel(k, -1)
	if want := words(8, 0, 8); !bytes.Equal(again.Data, want) {
		t.Errorf("a read after an open after the other node's close returned %x, not %x", again.Data, want)
	}
}

// The same by path, while another reader stored the new mtime and has yet to drop the page (issue #681).
func TestAnOpenByPathBesideADropAfterAFileattrReadsTheCloseBeforeIt(t *testing.T) {
	h, _, ino := pagedFile(t, 2)
	k := sim.NewMount(func() core.Tick { return h.ctx.Now }, sim.NewHistory(sim.New(1, sim.DefaultSettings()), 16))
	k.Lag(core.NewRand(laggingSeed()))
	h.kernel(k, -1)
	reader, opener := k.Process(1), k.Process(2)
	reader.Open("f", 0)
	h.kernel(k, -1)
	reader.Read(0, 8)
	h.kernel(k, -1)
	counterElsewhere(h, ino)
	h.ctx.Now += 2_000_000
	reader.Read(0, 8)
	h.kernel(k, 1)
	if !reader.Busy() {
		t.Fatal("the reader's page drop did not wait for its thread")
	}
	o := h.open(ino)
	h.release(ino, o.Fh)
	opener.Open("f", 0)
	h.kernel(k, -1)
	opener.Read(0, 8)
	h.kernel(k, -1)
	if want := words(8, 0, 8); !bytes.Equal(opener.Data, want) {
		t.Errorf("a read after an open by path after the other node's close returned %x, not %x", opener.Data, want)
	}
}

// laggingSeed is a seed whose first page drop waits for its thread.
func laggingSeed() uint64 {
	for s := uint64(1); ; s++ {
		r := core.NewRand(s)
		if r.Chance(1, 4) && r.Below(20_000) > 1000 {
			return s
		}
	}
}

// A request through a handle opened before another node's change says nothing of the drop of an open after it.
func TestAnOlderHandlesRequestIsNoProofOfALaterDrop(t *testing.T) {
	h, _, ino := pagedFile(t, 2)
	older := h.open(ino)
	if older.Flags&fuseproto.OpenKeepCache != 0 {
		t.Fatal("the first open kept the cache")
	}
	h.changedElsewhere(ino)
	h.open(ino)
	h.read(ino, older.Fh, 0, 8)
	if o := h.open(ino); o.Flags&fuseproto.OpenKeepCache != 0 {
		t.Error("a request through a handle opened before the change was taken for the drop of one opened after")
	}
}

// A write of the node's own beside another process's read has the reads owed another mtime: an open after it drops the pages.
func TestAnOpenAfterAWriteBesideAReadDropsTheCache(t *testing.T) {
	h, _, ino := pagedFile(t, 2)
	for range 2 {
		h.changedElsewhere(ino)
		h.read(ino, h.open(ino).Fh, 0, 8)
	}
	n := h.m.nodes[ino]
	n.lookups, n.dropped = 1, true
	w := h.openAs(ino, 2)
	if w.Flags&fuseproto.OpenKeepCache == 0 {
		t.Fatal("an open of an unchanged file dropped the cache")
	}
	h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: w.Fh, Size: 4096, PID: 7})
	h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: w.Fh, Size: 8, Data: words(9, 0, 8), PID: 8})
	if o := h.open(ino); o.Flags&fuseproto.OpenKeepCache != 0 {
		t.Error("an open after a write beside a read kept the cache")
	}
}

// After a restart the daemon knows of no drop: an old handle's request proves none, and the first open drops the pages.
func TestARestartedDaemonsFirstOpenDropsTheCache(t *testing.T) {
	h, _, ino := pagedFile(t, 2)
	old := h.open(ino)
	h.read(ino, old.Fh, 0, 8)
	if h.open(ino).Flags&fuseproto.OpenKeepCache == 0 {
		t.Fatal("an open of an unchanged file dropped the cache")
	}
	h.restart()
	h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: old.Fh, Size: 4096})
	if o := h.open(ino); o.Flags&fuseproto.OpenKeepCache != 0 {
		t.Error("the first open after a restart kept the cache")
	}
}
