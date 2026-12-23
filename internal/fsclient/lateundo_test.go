package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// losingDirect is a mount with a file of one page committed, open through fh, the volume's bytes sent
// through, not buffered.
func losingDirect(t *testing.T) (h *mount, ino, fh uint64) {
	h = newMount(t, Config{})
	ino, fh = h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, pieceLen)))
	h.ok(h.datasync(ino, fh))
	return h, ino, fh
}

// Nobody was told that the bytes of a failed direct write are stored, so once the kernel undid the write neither a
// crash nor a new session finds a loss in them. What another call wrote before, acknowledged, is one still.
func TestAnUndoneDirectWriteIsNoLoss(t *testing.T) {
	for name, end := range map[string]func(h *mount){
		"crash":       func(h *mount) { h.crash() },
		"new session": func(h *mount) { h.m.SetSession(9, &h.out); h.serve() },
	} {
		for _, own := range []bool{false, true} {
			h, ino, fh := losingDirect(t)
			at, want := uint64(pieceLen), fuseproto.Errno(0)
			if own {
				h.ok(h.write(ino, fh, at, words(2, 0, pieceLen)))
				at, want = at+pieceLen, EIO
			}
			h.failDirect([]fuseproto.Request{directAt(ino, fh, at), directAt(ino, fh, at+pieceLen)}, 1, 2)
			if errno, _ := h.cut(ino, fh, at, CallWrite); errno != 0 {
				t.Fatalf("%s: the undoing answered %d", name, errno)
			}
			end(h)
			if h.holdsLoss(ino) != own {
				t.Errorf("%s, another call's write acknowledged before %v: the mount holds a loss: %v", name, own, h.holdsLoss(ino))
			}
			late := h.openAs(ino, rdwr).Fh
			if e := h.readErrno(ino, late); e != want {
				t.Errorf("%s, another call's write acknowledged before %v: a read answers %d, want %d", name, own, e, want)
			}
			h.errno(h.sync(fuseproto.OpFsync, ino, late), want)
		}
	}
}

// The kernel's truncate after a failed direct write takes that call's bytes back and says nothing of what was lost
// before, even when it names 0, the size the kernel held. So it ends no loss, nor does one whose caller can't be told,
// as an io_uring's; a program's cut to 0 does. A restart forgets which handles are O_DIRECT.
func TestTheKernelsUndoingEndsNoLoss(t *testing.T) {
	for name, c := range map[string]struct {
		call Call
		ends bool
	}{"the kernel's": {CallWrite, false}, "untold": {CallUnknown, false}, "a program's": {CallTruncate, true}} {
		for _, wrote := range []bool{true, false} {
			h := newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20, Size: 100})
			ino, fh := h.create(meta.RootInode, "f")
			h.ok(h.write(ino, fh, 0, []byte("new")))
			h.crash()
			if size := h.getattrSize(ino); size != 0 {
				t.Fatalf("%s: %d bytes after the crash, want none", name, size)
			}
			if wrote {
				h.errno(h.send(directAt(ino, fh, 0)), ENOSPC)
			}
			h.cut(ino, fh, 0, c.call)
			if h.holdsLoss(ino) == c.ends {
				t.Errorf("%s truncate to 0, a WRITE failed %v: the mount holds the loss: %v", name, wrote, h.holdsLoss(ino))
			}
			want := EIO
			if c.ends {
				want = 0
			}
			h.errno(h.sync(fuseproto.OpFsync, ino, h.openAs(ino, rdwr).Fh), want)
		}
	}
}

// A daemon without the list of losses lists in its state which handles lost writes. Its successor holds a loss
// of each such file from that alone.
func TestAPredecessorWithNoListOfLossesLeavesThem(t *testing.T) {
	h, ino, fh := losing(t)
	hs := h.m.Handles(nil)
	h.m.unreported = unreportedList{}
	h.successor(hs, nil)
	late := h.openAs(ino, rdwr).Fh
	if e := h.readErrno(ino, late); e != EIO {
		t.Errorf("a read beside the loss answers errno %d, want EIO", e)
	}
	h.errno(h.sync(fuseproto.OpFsync, ino, late), EIO)
	h.errno(h.sync(fuseproto.OpFsync, ino, fh), EIO)
	h.ok(h.sync(fuseproto.OpFsync, ino, h.openAs(ino, rdwr).Fh))
}
