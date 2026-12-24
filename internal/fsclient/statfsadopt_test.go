package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A daemon that took over a mount holds no size of the files open on it, so it reads a file's before it says that
// a call grows it past the volume's room: state in, a file of 90 KiB in a volume of 100 KiB, open across a restart; state
// out, a call inside the file is taken, though it ends further from the file's start than the volume has room, and
// one that grows the file past the room is refused, whether or not the volume's usage was read since the restart.
func TestAFileOpenAcrossARestartIsNotCountedAsNew(t *testing.T) {
	const size, room = 90 << 10, 10 << 10
	setSize := func(n uint64) fuseproto.Request {
		return fuseproto.Request{Opcode: fuseproto.OpSetattr, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: n}}
	}
	write := func(off uint64, n int, flags uint32) fuseproto.Request {
		return fuseproto.Request{Opcode: fuseproto.OpWrite, Offset: off, Size: uint32(n), Data: pattern(n), Flags: flags}
	}
	for _, tc := range []struct {
		name string
		r    fuseproto.Request
		want fuseproto.Errno
		left uint64
	}{
		{"an overwrite", write(size-4096, 4096, 0), 0, size},
		{"an append that fits", write(size, room, openAppend), 0, size + room},
		{"one that does not", write(size, room+1, openAppend), ENOSPC, size},
		{"a truncate that shrinks the file", setSize(size - 4096), 0, size - 4096},
		{"one that grows it past the room", setSize(size + room + 1), ENOSPC, size},
		{"an allocation inside the size", fuseproto.Request{Opcode: fuseproto.OpFallocate, Offset: 0, Length: size, OpFlags: fuseproto.FallocKeepSize}, 0, size},
	} {
		for _, summed := range []bool{false, true} {
			h := newMount(t, Config{Size: size + room})
			h.ctx.Now = 1
			ino, fh := h.create(meta.RootInode, "f")
			h.ok(h.write(ino, fh, 0, pattern(size)))
			h.ok(h.sync(fuseproto.OpFsync, ino, fh))
			h.ctx.Now += StatfsCache
			h.successor(h.m.Handles(nil), h.m.Locks(nil))
			if summed {
				h.statfs()
			}
			r := tc.r
			r.NodeID, r.Fh = ino, fh
			if errno, _ := h.reply(h.send(r)); errno != int32(tc.want) {
				t.Errorf("%s, usage read %t: answered %d, want %d", tc.name, summed, errno, tc.want)
			}
			h.ok(h.sync(fuseproto.OpFsync, ino, fh))
			if a := h.attr(ino); a.Size != tc.left {
				t.Errorf("%s, usage read %t: the file is %d bytes, want %d", tc.name, summed, a.Size, tc.left)
			}
		}
	}
}

// Such a call of a file that is gone, or whose attributes can't be read, ends: with the file's own error, or
// as one of a file with no bytes would.
func TestACallAfterARestartOnAFileThatIsGoneEnds(t *testing.T) {
	h := newMount(t, Config{Size: 1 << 20})
	h.ctx.Now = 1
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(100)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.successor(h.m.Handles(nil), h.m.Locks(nil))
	h.apply(&meta.Txn{Ops: []meta.Op{meta.Delete(h.m.key(nil, ino, meta.InodeAttr, nil))}})
	h.errno(h.write(ino, fh, 0, pattern(100)), ENOENT)
	if n := h.m.Pending(); n != 0 {
		t.Errorf("%d requests are still in hand", n)
	}
}
