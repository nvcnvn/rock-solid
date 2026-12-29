package fsclient

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
)

// A crash loses writes of a file two programs have open, and the first one's fsync reports it: the state says that the
// second is still to hear of a loss told already. It hears, both write again, and a second crash loses that. The release before may
// leave that saying behind the later state, which has as many handles, so its successor can't tell whose it is. The new
// loss must reach a program that opens the file later all the same: its read fails, rather than answer the bytes from before the loss.
func TestALossIsNotHiddenByWhatAnEarlierStateSaid(t *testing.T) {
	h, ino, a := losing(t)
	b := h.openAs(ino, rdwr).Fh
	h.crash()
	h.errno(h.sync(fuseproto.OpFsync, ino, a), EIO)
	left, handles := h.m.Unreported(nil), len(h.m.Handles(nil))
	if !slices.Contains(left, Unreported{ino, Told}) {
		t.Fatalf("the state after the first fsync says %+v, and not that the loss was told", left)
	}
	h.errno(h.sync(fuseproto.OpFsync, ino, b), EIO)
	h.ok(h.write(ino, b, 0, []byte("newer")))
	hs, locks := h.m.Handles(nil), h.m.Locks(nil)
	if ls := h.m.Unreported(nil); len(ls) != 0 || len(hs) != handles || !hs[0].Lost {
		t.Fatalf("the state after the last write lists %+v and losses %+v; the test wants %d handles with an unsaved write, and no losses", hs, ls, handles)
	}
	h.successor(hs, locks)
	h.m.adoptUnreported(Doubtful(left))
	if e := h.readErrno(ino, h.openAs(ino, rdonly).Fh); e != EIO {
		t.Errorf("a read of a file opened after the second loss answered errno %d, want EIO", e)
	}
	h.errno(h.sync(fuseproto.OpFsync, ino, h.openAs(ino, rdonly).Fh), EIO)
	if e := h.readErrno(ino, h.openAs(ino, rdonly).Fh); e != 0 {
		t.Errorf("once an fsync reported the loss, a read answered errno %d", e)
	}
}
