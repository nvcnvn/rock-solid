package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// mappedAt is the kernel's writeback of a page a program dirtied through a mapping: it goes through any handle of the file that can write, with
// FUSE_WRITE_CACHE and no open flags (fuse_writepage_args_setup).
func mappedAt(ino, fh, off uint64) fuseproto.Request {
	return fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Offset: off, Size: pieceLen, Data: words(7, int64(off), pieceLen), OpFlags: fuseproto.WriteCache}
}

// An O_DIRECT write of a ring fails, and the kernel writes a mapped page back through the same handle before its truncate to the size it holds
// comes, whose caller can't be told. The truncate takes nothing of what another node committed past that size, as without the mapped page.
func TestAMappedPageWrittenBackBeforeAnUndoingCutsNothingCommitted(t *testing.T) {
	for _, mapped := range []bool{false, true} {
		h, b, ino, fh, bfh := sharedRanges(t)
		b.ok(b.write(ino, bfh, 8*pieceLen, words(9, 0, pieceLen)))
		b.ok(b.datasync(ino, bfh))
		h.failDirect([]fuseproto.Request{directAt(ino, fh, pieceLen)}, 0, 1)
		if mapped {
			h.ok(h.send(mappedAt(ino, fh, 0)))
		}
		if errno, size := h.cut(ino, fh, pieceLen, CallUnknown); errno != int32(EIO) || size != 9*pieceLen {
			t.Errorf("a mapped page written back: %t: answered %d, and the file has %d bytes, not the %d another node committed", mapped, errno, size, 9*pieceLen)
		}
	}
}

// As above, with every WRITE refused for a lock left behind, through a handle whose earlier direct write succeeded.
func TestAMappedPageRefusedForALeftLockKeepsTheHandleDirect(t *testing.T) {
	for _, mapped := range []bool{false, true} {
		h := newMount(t, Config{})
		h.ctx.Now = 1
		lock, lfh := h.create(meta.RootInode, "lock")
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, words(1, 0, pieceLen)))
		h.close(ino, fh, 0)
		h.ok(h.send(lk(fuseproto.OpSetlk, lock, lfh, 1, 0, wholeFile, fuseproto.LockWrite, true)))
		h.m.SetSession(8, &h.out)
		h.serve()
		fh = h.openAs(ino, 2|openDirect).Fh
		b := otherNode(h)
		b.m.cfg.Session = 9
		bfh := b.open(ino).Fh
		b.ok(b.write(ino, bfh, pieceLen, words(9, 0, pieceLen)))
		b.ok(b.datasync(ino, bfh))
		h.errno(h.send(directAt(ino, fh, pieceLen)), EIO)
		if mapped {
			h.errno(h.send(mappedAt(ino, fh, 0)), EIO)
		}
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: lock, Fh: lfh, LockOwner: 1, OpFlags: fuseproto.ReleaseFlockUnlock}))
		if errno, size := h.cut(ino, fh, pieceLen, CallUnknown); errno != int32(EIO) || size != 2*pieceLen {
			t.Errorf("a mapped page refused: %t: answered %d, and the file has %d bytes, not the %d another node committed", mapped, errno, size, 2*pieceLen)
		}
	}
}
