package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A drain ends the mount's claim to bytes past the size a truncate on another node set, in memory only. A daemon that
// dies before it read the new attributes, or right after, leaves a successor that commits no size over the truncate's.
func TestASuccessorOfADrainedMountRaisesNoSizeOverTheTruncates(t *testing.T) {
	for _, answered := range []bool{false, true} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, pattern(8192)))
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		h.ok(h.write(ino, fh, 8192, pattern(4096)))
		h.truncatedElsewhere(ino)
		h.held = !answered
		h.m.Drain(&h.ctx, h.ask(ino), &h.out)
		h.serve()
		if !answered && len(h.reads) == 0 {
			t.Fatal("the drain sent no read, so its cut is not in hand")
		}
		h.held = false
		h.successor(h.m.Handles(nil), h.m.Locks(nil))
		h.purgeEnds(ino)
		first := h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: fh})
		if errno, _ := h.reply(first); (errno == 0) != answered {
			t.Errorf("answered %v: the first FSYNC answered errno %d", answered, errno)
		}
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		if got := h.attr(ino).Size; got != 8192 {
			t.Fatalf("answered %v: the file is %d bytes after the successor's FSYNC, want the truncate's 8192", answered, got)
		}
		if got := h.read(ino, h.open(ino).Fh, 0, 16384); len(got) != 8192 {
			t.Fatalf("answered %v: a read finds %d bytes, want 8192", answered, len(got))
		}
	}
}
