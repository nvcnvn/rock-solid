package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A buffered write to f is acknowledged, then the daemon crashes and its successor adopts the
// writer's handle with the loss. The program cuts the file to 0 bytes with a SETATTR, which ends
// the loss because the lost bytes are no longer in the file. A read through the writer's handle,
// still to be told of the loss, must succeed rather than fail EIO.
func TestACutToZeroEndsTheReadsOfAHandleStillToBeTold(t *testing.T) {
	h, ino, fh := losing(t)
	h.crash()
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize}}))
	if e := h.readErrno(ino, fh); e != 0 {
		t.Fatalf("a read of the cut file through a handle still to be told answered errno %d, want success", e)
	}
	h.close(ino, fh, EIO)
}

// A file has two cached handles open when a crash loses an acknowledged write; one fsync reports
// the loss, leaving the other still to be told. The file is then cut to 0 bytes on the node, so the
// lost bytes are no longer in it. A read through the told handle must succeed, not fail EIO because
// the handle still to be told was marked gone by the cut.
func TestACutToZeroEndsACachedReadBesideAHandleStillToBeTold(t *testing.T) {
	h, ino, fh := losing(t)
	other := h.openAs(ino, rdwr).Fh
	h.crash()
	h.errno(h.sync(fuseproto.OpFsync, ino, fh), EIO)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize}}))
	h.purgeEnds(ino)
	if e := h.readErrno(ino, fh); e != 0 {
		t.Fatalf("after the cut to 0 bytes, a read through the told cached handle answered errno %d, want success", e)
	}
	h.errno(h.sync(fuseproto.OpFsync, ino, other), EIO)
}

// A buffered write is acknowledged and lost by a crash, and the file is then cut to 0 bytes, which ends
// the loss. Before the writer's handle is told, the daemon crashes again. The handle's close then fails
// once with the loss, but the cut ended it, so the handle's next fsync and read must succeed.
func TestACutEndsTheLossForAHandleStillToBeToldAcrossARestart(t *testing.T) {
	h, ino, fh := losing(t)
	h.crash()
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize}}))
	h.purgeEnds(ino)
	h.crash()
	h.errno(h.sync(fuseproto.OpFlush, ino, fh), EIO)
	if e, _ := h.reply(h.sync(fuseproto.OpFsync, ino, fh)); e != 0 {
		t.Fatalf("the next fsync after the close that told the handle answered errno %d, want success: the cut ended the loss", e)
	}
	if e := h.readErrno(ino, fh); e != 0 {
		t.Fatalf("a read through the handle after its close answered errno %d, want success", e)
	}
}

// A file of no committed bytes has an acknowledged buffered write; the daemon crashes and loses it,
// so the file's loss waits for an fsync. A program opens the file with O_CREAT and O_TRUNC, which
// truncates it to 0 bytes as a SETATTR of size 0 would; the lost bytes are in the file no more, so
// the loss ends and the new handle's fsync succeeds.
func TestAnOTruncCreateOfAnEmptyLostFileEndsTheLoss(t *testing.T) {
	h := newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("new")))
	h.crash()
	if !h.holdsLoss(ino) {
		t.Fatalf("setup: the crash lost no writes: %+v", h.m.Unreported(nil))
	}
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"),
		Mode: uint32(meta.ModeFile | 0o644), Flags: rdwr | oTrunc})
	b := h.ok(u)
	e, _ := fuseproto.DecodeEntry(b[:128])
	o, err := fuseproto.DecodeOpen(b[128:])
	if err != nil {
		t.Fatal(err)
	}
	if errno, _ := h.reply(h.sync(fuseproto.OpFsync, e.NodeID, o.Fh)); errno != 0 {
		t.Fatalf("after O_CREAT|O_TRUNC of the empty lost file, the new handle's fsync answered errno %d, want 0: the cut ended the loss", errno)
	}
	h.errno(h.sync(fuseproto.OpFsync, ino, fh), EIO)
}

// A file loses writes, a handle opened beside that loss is answered direct, and the loss is reported
// by another handle. The direct handle's session then ends while the kernel still holds it open, and
// a cached handle of the new session loses writes of its own and reports them. Reads through that
// cached handle must work: the old session's handle is direct and holds no page, so it is no cached
// handle left untold.
func TestAFencedDirectHandleHoldsUpNoCachedRead(t *testing.T) {
	h, ino, fh := losing(t)
	h.crash()
	d := h.openAs(ino, rdwr)
	if d.Flags&fuseproto.OpenDirectIO == 0 {
		t.Fatalf("an open beside the loss answered flags %#x, want direct I/O", d.Flags)
	}
	h.close(ino, fh, EIO)
	h.errno(h.sync(fuseproto.OpFsync, ino, d.Fh), EIO)
	h.ok(h.sync(fuseproto.OpFsync, ino, d.Fh))
	h.getattrSize(ino)
	h.m.SetSession(8, &h.out)
	h.serve()

	c := h.openAs(ino, rdwr)
	if c.Flags&fuseproto.OpenDirectIO != 0 {
		t.Fatalf("the new session's open answered flags %#x, want cached", c.Flags)
	}
	h.ok(h.write(ino, c.Fh, 0, []byte("new")))
	h.errno(h.refused(fuseproto.OpFlush, ino, c.Fh), ENOSPC)
	h.errno(h.sync(fuseproto.OpFsync, ino, c.Fh), ENOSPC)

	if e := h.readErrno(ino, c.Fh); e != 0 {
		t.Fatalf("a read through the cached handle after its loss was reported answered errno %d, want success", e)
	}
}

// A file lost acknowledged writes at a crash. One handle reports the loss with its fsync and a
// later write keeps the file dirty. The other handle, open at the loss and never told, is released
// with no FLUSH: the mount answers RELEASE before its own commit of the write, which waits. The
// kernel no longer holds that handle, so a read through the told cached handle must not fail EIO
// for its untold loss.
func TestAReleasedUntoldHandleHoldsUpNoCachedRead(t *testing.T) {
	h, ino, fh := losing(t)
	other := h.openAs(ino, rdwr).Fh
	h.crash()
	h.errno(h.sync(fuseproto.OpFsync, ino, other), EIO)
	h.m.cfg.Grants, h.m.cfg.WriteBack = nil, 0
	h.ok(h.write(ino, other, 3, []byte("new")))
	h.held = true
	h.ok(h.release(ino, fh))
	h.held = false
	if e := h.readErrno(ino, other); e != 0 {
		t.Fatalf("a read through the told cached handle answered errno %d after the other handle's RELEASE, want success", e)
	}
}

// A buffered extending write to f is acknowledged, then a READ flushes it and the disk refuses
// that flush for space, losing it while the writer's handle is left to be told. A program opens f
// after the loss and gets a handle that owes the loss at its next fsync. The daemon then crashes
// before either handle is told. The later handle's close must still succeed, as a later handle's
// close never fails.
func TestALaterHandlesCloseAfterARestartStillSucceeds(t *testing.T) {
	h := newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("old")))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.ok(h.write(ino, fh, 3, []byte("new")))
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Size: 8})
	if len(h.chunks) != 1 || h.chunks[0].Read {
		t.Fatalf("a read beside a buffered write sent %+v, want one flush", h.chunks)
	}
	c := h.chunks[0]
	h.chunks = nil
	h.m.ChunkDone(&h.ctx, &chunkstore.Completion{Token: c.Token, Off: c.Off, Status: chunkstore.StatusNoSpace, Buf: core.NoBuf}, &h.out)
	h.serve()
	h.held = false
	h.reply(u)
	late := h.openAs(ino, rdwr).Fh
	h.crash()
	if errno, _ := h.reply(h.sync(fuseproto.OpFlush, ino, late)); errno != 0 {
		t.Fatalf("the later handle's close after the restart answered errno %d, want 0", errno)
	}
	h.errno(h.sync(fuseproto.OpFlush, ino, fh), EIO)
}
