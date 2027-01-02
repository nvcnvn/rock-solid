package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A buffered write to f is acknowledged and the daemon crashes, leaving its successor a loss no
// fsync reported and the writer's handle still open with the loss to tell. A read through a handle
// opened after the loss fails EIO and the mount logs the file and names it among the files a read
// failed of; a read through the adopted handle that itself holds the loss fails EIO too, and must
// log and name the file the same way.
func TestAReadThroughAHandleHoldingTheLossLogsAndNamesTheFile(t *testing.T) {
	for name, reader := range map[string]func(h *mount, ino, fh uint64) uint64{
		"handle opened after the loss": func(h *mount, ino, _ uint64) uint64 { return h.openAs(ino, rdwr).Fh },
		"handle holding the loss":      func(_ *mount, _, fh uint64) uint64 { return fh },
	} {
		t.Run(name, func(t *testing.T) {
			h, ino, fh := losing(t)
			h.crash()
			if !h.holdsLoss(ino) {
				t.Fatal("the successor holds no unreported loss of the file")
			}
			h.m.losses = nil
			if e := h.readErrno(ino, reader(h, ino, fh)); e != EIO {
				t.Fatalf("the read beside the loss answered errno %d, want EIO", e)
			}
			if len(h.m.losses) != 1 || !h.m.losses[0].Unread || h.m.losses[0].Ino != ino {
				t.Fatalf("the failed read left %+v to log, want the file %#x as unread", h.m.losses, ino)
			}
			if got := h.m.unreadableFiles(h.ctx.Now, nil); len(got) != 1 || got[0] != ino {
				t.Fatalf("the facts name %v as unread, want the file %#x", got, ino)
			}
		})
	}
}

// A file has a committed prefix and a buffered extending write acknowledged when its
// session ends, losing that write; a handle opened under the new session reports the loss.
// The old handle, fenced by the session's end, must then fail every call, its statx through
// the handle included, rather than answer the committed size.
func TestAHandleOfAnEndedSessionsStatxFailsWithTheLoss(t *testing.T) {
	h := newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("old")))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.ok(h.write(ino, fh, 3, []byte("new")))
	h.m.SetSession(9, &h.out)
	h.serve()
	late := h.openAs(ino, rdwr).Fh
	h.errno(h.sync(fuseproto.OpFsync, ino, late), EIO)
	r := fuseproto.Request{Opcode: fuseproto.OpStatx, NodeID: ino, OpFlags: fuseproto.GetattrFh, Fh: fh, StatxMask: fuseproto.StatxBasic}
	if errno, b := h.reply(h.send(r)); errno != int32(EIO) {
		t.Fatalf("the old handle's STATX after the loss was reported answered errno %d, %d bytes, want EIO", errno, len(b))
	}
}

// A refused flush loses the file's buffered write for want of space, and the writer's fsync fails
// ENOSPC. A handle opened after the loss is owed ENOSPC at its next fsync, and its reads must fail
// with that same error until then; they fail EIO instead.
func TestAReadAfterARefusedFlushFailsWithSpaceNotIO(t *testing.T) {
	h, ino, fh := losing(t)
	h.errno(h.refused(fuseproto.OpFlush, ino, fh), ENOSPC)
	late := h.openAs(ino, rdwr).Fh
	if e := h.readErrno(ino, late); e != ENOSPC {
		t.Fatalf("a read through a handle opened after the refused flush answered errno %d, want ENOSPC", e)
	}
}

// A file lost an acknowledged write and has no handle left open. Its last name is removed by an
// unlink whose Txn lands before the daemon dies, and whose resent call is answered from the replay
// record. The removal of the last name must end the file's loss, so the mount holds no unreported
// loss for the removed file afterwards.
func TestARemovalAnsweredFromItsReplayRecordEndsTheLoss(t *testing.T) {
	h, ino, fh := losing(t)
	h.crash()
	h.close(ino, fh, EIO)
	if !h.holdsLoss(ino) {
		t.Fatal("setup: the file's loss was ended before its name was removed")
	}
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")})
	h.drainHeld()
	h.held = false
	h.successor(h.m.Handles(nil), h.m.Locks(nil))
	h.ok(h.resend(fuseproto.Request{Opcode: fuseproto.OpUnlink, Unique: u, NodeID: meta.RootInode, Name: []byte("f")}))
	if h.holdsLoss(ino) {
		t.Fatalf("the mount still holds the loss %+v of the file whose last name it removed", h.m.Unreported(nil))
	}
}

// A file lost its acknowledged write in a crash, its last handle's RELEASE was answered while its
// own commit is still in flight, and its last name is removed. No handle is open on the file and no
// open is under way, so the removal must end the loss, as it does when no release is in flight.
func TestARemovalOfTheLastNameEndsTheLossWhileAReleaseIsInFlight(t *testing.T) {
	h, ino, fh := losing(t)
	h.crash()
	h.held = true
	u := h.release(ino, fh)
	h.ok(u)
	for len(h.sent) == 0 {
		if len(h.reads) == 0 {
			t.Fatal("the release sent no Txn")
		}
		rd := h.reads[0]
		h.reads = h.reads[1:]
		h.answerRead(rd)
		h.serve()
	}
	releaseTxn := h.sent[0]
	h.sent = nil
	un := h.unlink("f")
	for len(h.sent) == 0 {
		if len(h.reads) == 0 {
			t.Fatal("the unlink sent no Txn")
		}
		rd := h.reads[0]
		h.reads = h.reads[1:]
		h.answerRead(rd)
		h.serve()
	}
	unlinkTxn := h.sent[0]
	h.sent = nil
	h.answerTxn(unlinkTxn)
	h.serve()
	h.ok(un)
	h.held = false
	h.answerTxn(releaseTxn)
	h.serve()
	if h.m.handles[fh] != nil {
		t.Fatalf("the release did not finish")
	}
	if h.holdsLoss(ino) {
		t.Fatalf("after the last-name removal and the finished release the mount still holds the loss %+v", h.m.Unreported(nil))
	}
}

// A file whose buffered write a crash lost has its last name removed while a CREATE of the
// same name is in flight. The CREATE had read the old file's entry, so the removal waits to
// end the loss; the CREATE then finds the old file unlinked and remakes the name on a new
// inode, handing out no handle on the old one. The old file's loss must end once no handle
// or open on it is left.
func TestARemovalWaitingForACreateThatRemakesTheNameEndsTheLoss(t *testing.T) {
	h, ino, fh := losing(t)
	h.crash()
	h.close(ino, fh, EIO)
	if h.m.unreported.of(ino) == nil {
		t.Fatal("the crash loss was reported already")
	}

	h.held = true
	create := h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Flags: rdwr, Mode: uint32(meta.ModeFile | 0o644)})
	waiting := false
	for i := 0; i < 100 && !waiting; i++ {
		h.serve()
		switch {
		case len(h.m.ops) == 1 && h.m.ops[0].child == ino && len(h.reads) == 1:
			waiting = true
		case len(h.sent) > 0:
			s := h.sent[0]
			h.sent = h.sent[1:]
			h.answerTxn(s)
		case len(h.reads) > 0:
			rd := h.reads[0]
			h.reads = h.reads[1:]
			h.answerRead(rd)
		default:
			t.Fatal("the CREATE sent nothing to answer")
		}
	}
	if !waiting {
		t.Fatal("the CREATE never waited on the old file's attributes")
	}

	h.held = false
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")}))
	if h.m.unreported.of(ino) == nil {
		t.Fatal("the unlink ended the loss while the CREATE was still to read the old file")
	}

	for len(h.reads) > 0 {
		rd := h.reads[0]
		h.reads = h.reads[1:]
		h.answerRead(rd)
		h.serve()
	}
	h.ok(create)
	if got := h.names("f"); got == 0 || got == ino {
		t.Fatalf("after the CREATE the name f names %#x, want a new file", got)
	}
	if h.m.unreported.of(ino) != nil {
		t.Fatalf("after the CREATE remade the name on a new file, the mount still holds the removed old file's loss: %+v", h.m.Unreported(nil))
	}
}
