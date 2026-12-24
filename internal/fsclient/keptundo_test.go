package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
)

// An append placed past the kernel's own offset, answered and kept, stays in the file when its daemon died before the
// kernel undid a failed direct call by a truncate whose sender nobody can tell: state in, a page of this node's, one of
// another's and the append after both, then a crash; state out, all three pages, whether the call failed before the
// kernel sent a WRITE of it, or a WRITE of it failed before the crash and a stat has told the kernel the size since.
// Without either mark of the state, that the open file is O_DIRECT and that a direct WRITE failed, the truncate is
// a program's, cuts the append and answers 0.
func TestAKeptAppendOutlivesAnUndoingWhoseCallerCantBeTold(t *testing.T) {
	for _, tc := range []struct {
		name   string
		failed bool
		forget func(h *mount, ino, fh uint64)
	}{
		{"before a WRITE was sent", false, nil},
		{"after one failed, and a stat", true, nil},
		{"the open flags in no state", false, func(h *mount, _, fh uint64) { h.m.handles[fh].odirect = false }},
		{"the failed WRITE in no state, and a stat", true, func(h *mount, ino, _ uint64) { h.m.nodes[ino].failed = false }},
	} {
		h, ino, fh := sharedLog(t, Config{Grants: granted(0, 64), WriteBack: 1 << 20, Size: 3*pieceLen + 100}, true)
		if tc.failed {
			h.m.changed = false
			h.errno(h.send(pieces(ino, fh, 2*pieceLen, words(3, 0, pieceLen))[0]), ENOSPC)
			if !h.m.changed {
				t.Errorf("%s: no state is written before the failed WRITE's answer", tc.name)
			}
		}
		if h.m.nodes[ino].wb.buf == core.NoBuf {
			t.Fatal("the append is not buffered")
		}
		h.keptSuccessor(ino, true)
		if tc.forget != nil {
			tc.forget(h, ino, fh)
		}
		if tc.failed {
			h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}))
		}
		errno, _ := h.cutAlone(ino, fh, 2*pieceLen)
		want, left := int32(EIO), uint64(3*pieceLen)
		if tc.forget != nil {
			want, left = 0, 2*pieceLen
		}
		h.ok(h.datasync(ino, fh))
		if size := h.attr(ino).Size; errno != want || size != left {
			t.Errorf("%s: the truncate answered %d and left %d bytes, want %d and %d", tc.name, errno, size, want, left)
		}
	}
}

// So it does when the successor got a later WRITE of the call that failed, whose place does not tell how far an append
// before it was moved: state in, the same three pages, the first of the call's two WRITEs failed before the crash and the second
// after it; state out, all three pages once the kernel undid the call.
func TestAKeptAppendOutlivesACallCutByTheCrash(t *testing.T) {
	h, ino, fh := sharedLog(t, Config{Grants: granted(0, 64), WriteBack: 1 << 20, Size: 3*pieceLen + 100}, true)
	rs := pieces(ino, fh, 2*pieceLen, words(3, 0, 2*pieceLen))
	h.errno(h.send(rs[0]), ENOSPC)
	h.keptSuccessor(ino, true)
	h.errno(h.send(rs[1]), ENOSPC)
	if errno, _ := h.cut(ino, fh, 2*pieceLen, CallWrite); errno != 0 {
		t.Errorf("the undoing answered %d", errno)
	}
	h.wantLog("a call cut by the crash", ino, fh, 3*pieceLen)
}
