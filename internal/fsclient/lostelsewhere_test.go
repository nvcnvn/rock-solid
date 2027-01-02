package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// laterSync moves h's clock on to the timer the machine asked for, which fires.
func (h *mount) laterSync() {
	h.t.Helper()
	at := h.m.SyncDue()
	if at == 0 {
		return
	}
	h.ctx.Now = max(h.ctx.Now, at)
	h.m.SyncUnsynced(&h.ctx, &h.out)
	h.serve()
}

// A file lost writes no fsync reported, a read of it fails, and the facts name it. Another node then deletes it: the
// mount lets go of the loss at its next look, as nobody can sync the file, so the facts name it no more. One that only
// has another name keeps the loss, and its fsync reports it.
func TestTheFactsNameNoLostFileAnotherNodeDeleted(t *testing.T) {
	for _, deleted := range []bool{true, false} {
		h, o, files := losingNames(t, "f")
		ino := files["f"]
		late := h.openAs(ino, rdwr).Fh
		if e := h.readErrno(ino, late); e != EIO {
			t.Fatalf("the read answered errno %d", e)
		}
		h.ok(h.release(ino, late))
		if got := h.m.unreadableFiles(h.ctx.Now, nil); len(got) != 1 {
			t.Fatalf("the facts name %v after the failed read, want the file", got)
		}
		if deleted {
			o.ok(o.unlink("f"))
		} else {
			o.ok(o.rename(meta.RootInode, "f", meta.RootInode, "g"))
		}
		h.laterSync()
		if got := h.m.unreadableFiles(h.ctx.Now, nil); len(got) == 0 != deleted {
			t.Errorf("deleted %v: after the next look the facts name %v", deleted, got)
		}
		if h.holdsLoss(ino) == deleted {
			t.Errorf("deleted %v: the mount holds the loss: %v", deleted, !deleted)
		}
		if !deleted {
			h.errno(h.sync(fuseproto.OpFsync, ino, h.openAs(ino, rdwr).Fh), EIO)
		}
	}
}

// Another node deletes a file that lost writes while the program that wrote it has it open here: the facts name it no
// more, as nobody can sync it by a name, but the writer's reads and its fsync still fail. Its close then ends the loss.
func TestTheWriterOfAFileDeletedElsewhereStillHearsOfItsLoss(t *testing.T) {
	for _, syncs := range []bool{true, false} {
		h, ino, fh := losing(t)
		o := h.another()
		h.crash()
		if e := h.readErrno(ino, fh); e != EIO {
			t.Fatalf("the read answered errno %d", e)
		}
		o.ok(o.unlink("f"))
		h.laterSync()
		if got := h.m.unreadableFiles(h.ctx.Now, nil); len(got) != 0 {
			t.Errorf("the facts name %v, a file nobody can open", got)
		}
		if e := h.readErrno(ino, fh); e != EIO || !h.holdsLoss(ino) {
			t.Errorf("a read of the deleted file answered errno %d, its loss held: %v", e, h.holdsLoss(ino))
		}
		if syncs {
			h.errno(h.sync(fuseproto.OpFsync, ino, fh), EIO)
			h.close(ino, fh, 0)
		} else {
			h.close(ino, fh, EIO)
		}
		if h.holdsLoss(ino) {
			t.Errorf("synced %v: the loss outlived the file's last handle", syncs)
		}
	}
}
