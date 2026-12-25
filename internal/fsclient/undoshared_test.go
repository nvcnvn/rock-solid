package fsclient

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// sharedRanges is a file of one committed page that node A and node B have open, each to write ranges
// of its own with no lock.
func sharedRanges(t *testing.T) (a, b *mount, ino, afh, bfh uint64) {
	a = newMount(t, Config{})
	a.ctx.Now = 1
	ino, afh = a.create(meta.RootInode, "f")
	a.ok(a.write(ino, afh, 0, words(1, 0, pieceLen)))
	a.ok(a.datasync(ino, afh))
	b = otherNode(a)
	bfh = b.open(ino).Fh
	a.peers = []*mount{a, b}
	b.peers = a.peers
	return
}

func (h *mount) wantPage(name string, ino, at, call uint64) {
	h.t.Helper()
	want := make([]byte, pieceLen)
	if call != 0 {
		want = words(call, 0, pieceLen)
	}
	if size, d := h.attr(ino).Size, h.data[ino]; size < at+pieceLen || !bytes.Equal(d[at:at+pieceLen], want) {
		h.t.Errorf("%s: of %d bytes, the page at %d is not as call %d left it", name, size, at, call)
	}
}

// The kernel's undoing of a call that failed on one node takes nothing another node wrote and has not
// synced, whether nothing of the call landed, a part did, or an fsync committed that part: it sends
// no Txn. The undoing node then stats, reads and appends by the file's true size, which its kernel
// did not hold.
func TestTheKernelsUndoingReachesNoOtherNode(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failsAt int
		commits bool
		call    Call
		answer  fuseproto.Errno
	}{
		{"nothing landed", 0, false, CallWrite, 0},
		{"a part landed", 1, false, CallWrite, 0},
		{"a part committed", 1, true, CallWrite, 0},
		{"a part landed, the caller untold", 1, false, CallUnknown, EIO},
		{"a part committed, the caller untold", 1, true, CallUnknown, EIO},
	} {
		h, b, ino, fh, bfh := sharedRanges(t)
		b.ok(b.write(ino, bfh, 8*pieceLen, words(9, 0, pieceLen)))
		h.failDirect([]fuseproto.Request{directAt(ino, fh, pieceLen), directAt(ino, fh, 2*pieceLen)}, tc.failsAt, 2)
		if tc.commits {
			h.ok(h.datasync(ino, fh))
		}
		sent := len(h.txns)
		if errno, _ := h.cut(ino, fh, pieceLen, tc.call); errno != int32(tc.answer) {
			t.Errorf("%s: the undoing answered %d", tc.name, errno)
		}
		if len(h.txns) != sent {
			t.Errorf("%s: the undoing sent %d Txns", tc.name, len(h.txns)-sent)
		}
		b.ok(b.datasync(ino, bfh))
		h.wantPage(tc.name, ino, 8*pieceLen, 9)
		if size := h.attr(ino).Size; size != 9*pieceLen {
			t.Errorf("%s: size %d, want %d", tc.name, size, 9*pieceLen)
		}
		if size := h.getattrSize(ino); size != 9*pieceLen {
			t.Errorf("%s: a stat of the undoing node answers %d", tc.name, size)
		}
		if got := h.read(ino, fh, 8*pieceLen, pieceLen); !bytes.Equal(got, words(9, 0, pieceLen)) {
			t.Errorf("%s: a read of the undoing node past the size it had answers %d bytes, not the other node's", tc.name, len(got))
		}
		h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
		h.ok(h.send(pieces(ino, fh, pieceLen, words(4, 0, pieceLen))[0]))
		h.ok(h.datasync(ino, fh))
		h.wantPage(tc.name, ino, 8*pieceLen, 9)
		h.wantPage(tc.name, ino, 9*pieceLen, 4)
	}
}

// An append right after an undone one goes to where that one began.
func TestAnAppendAfterAnUndoneOneGoesToTheEnd(t *testing.T) {
	h, ino, fh := sharedLog(t, Config{}, true)
	h.failDirect(pieces(ino, fh, 2*pieceLen, words(3, 0, 3*pieceLen)), 1, 3)
	if errno, _ := h.cut(ino, fh, 2*pieceLen, CallWrite); errno != 0 {
		t.Errorf("answered %d", errno)
	}
	h.ok(h.send(pieces(ino, fh, 2*pieceLen, words(4, 0, pieceLen))[0]))
	h.wantLog("the append after", ino, fh, 4*pieceLen)
	h.wantPage("the append after", ino, 3*pieceLen, 4)
}

// What a failed call stored past the end reads as zeros once a write of either node leaves a gap over
// it: the write finds it, and has the file settled.
func TestAGapOverAnUndoneCallsBytesReadsZeros(t *testing.T) {
	for _, other := range []bool{false, true} {
		h, b, ino, fh, bfh := sharedRanges(t)
		h.failDirect([]fuseproto.Request{directAt(ino, fh, pieceLen), directAt(ino, fh, 2*pieceLen)}, 1, 2)
		if errno, _ := h.cut(ino, fh, pieceLen, CallWrite); errno != 0 {
			t.Fatalf("answered %d", errno)
		}
		if bytes.Equal(h.data[ino][pieceLen:2*pieceLen], make([]byte, pieceLen)) {
			t.Fatal("no part of the call landed")
		}
		w, wfh := h, fh
		if other {
			w, wfh = b, bfh
		}
		w.ok(w.write(ino, wfh, 6*pieceLen, words(4, 0, pieceLen)))
		w.ok(w.datasync(ino, wfh))
		for at := uint64(pieceLen); at < 6*pieceLen; at += pieceLen {
			h.wantPage(map[bool]string{false: "its own write", true: "the other node's"}[other], ino, at, 0)
		}
		h.wantPage("the write", ino, 6*pieceLen, 4)
	}
}

// A part of a failed call that landed under what another node wrote before it stays at its place, as
// it does where that write came first on one machine and the call extended nothing.
func TestAFailedCallsPartUnderAnotherNodesEarlierWriteStaysInItsPlace(t *testing.T) {
	h, b, ino, fh, bfh := sharedRanges(t)
	b.ok(b.write(ino, bfh, 6*pieceLen, words(9, 0, pieceLen)))
	r := directAt(ino, fh, pieceLen)
	h.failDirect([]fuseproto.Request{r, directAt(ino, fh, 2*pieceLen)}, 1, 2)
	if errno, _ := h.cut(ino, fh, pieceLen, CallWrite); errno != 0 {
		t.Fatalf("answered %d", errno)
	}
	b.ok(b.datasync(ino, bfh))
	size, d := h.attr(ino).Size, h.data[ino]
	if size != 7*pieceLen || !slices.Equal(d[pieceLen:2*pieceLen], r.Data) {
		t.Errorf("size %d, or the part that landed is not what the call wrote there", size)
	}
	for at := uint64(2 * pieceLen); at < 6*pieceLen; at += pieceLen {
		h.wantPage("the rest", ino, at, 0)
	}
	h.wantPage("the other node's write", ino, 6*pieceLen, 9)
}

// A node refuses every change while a program still holds a lock of a session the mount left, so it fails the first WRITE of a ring that turned
// O_DIRECT on after its open. The lock is let go, and then the kernel's truncate to the size it holds comes, whose caller can't be told. It takes
// nothing of what another node committed past that size.
func TestTheUndoingOfAWriteRefusedForALeftLockCutsNothingCommitted(t *testing.T) {
	h := newMount(t, Config{})
	h.ctx.Now = 1
	lock, lfh := h.create(meta.RootInode, "lock")
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, pieceLen)))
	h.close(ino, fh, 0)
	h.ok(h.send(lk(fuseproto.OpSetlk, lock, lfh, 1, 0, wholeFile, fuseproto.LockWrite, true)))
	h.m.SetSession(8, &h.out)
	h.serve()
	fh = h.open(ino).Fh
	b := otherNode(h)
	b.m.cfg.Session = 9
	bfh := b.open(ino).Fh
	b.ok(b.write(ino, bfh, pieceLen, words(9, 0, pieceLen)))
	b.ok(b.datasync(ino, bfh))
	h.errno(h.send(directAt(ino, fh, pieceLen)), EIO)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: lock, Fh: lfh, LockOwner: 1, OpFlags: fuseproto.ReleaseFlockUnlock}))
	if errno, size := h.cut(ino, fh, pieceLen, CallUnknown); errno != int32(EIO) || size != 2*pieceLen {
		t.Errorf("answered %d, and the file has %d bytes, not the %d another node committed", errno, size, 2*pieceLen)
	}
}
