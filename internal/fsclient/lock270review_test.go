package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// An ftruncate(fd, 0) under the lock, the daemon holding size 0 from before the grant, truncates
// the previous holder's 8 bytes; planted truncHeldSize, it is taken for a no-op.
func TestReviewATruncateUnderTheLockCutsThePreviousHoldersBytes(t *testing.T) {
	for _, planted := range []bool{false, true} {
		h := newMount(t, Config{})
		h.m.plant.truncHeldSize = planted
		ino, fh := h.create(meta.RootInode, "counter")
		previousHolderWrote(h, ino)
		h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize | fuseproto.AttrFh, Fh: fh, Size: 0}}))
		if got := h.attr(ino).Size; (got == 0) == planted {
			t.Errorf("truncHeldSize %v: after ftruncate(0) under the lock the store holds size %d", planted, got)
		}
	}
}

// An ftruncate(fd, 16) under the lock, the daemon holding size 16 from before the grant and the
// previous holder having truncated the file to 0, sets size 16.
func TestATruncateUnderTheLockToTheSizeHeldBeforeTheGrantSetsIt(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "counter")
	h.ok(h.write(ino, fh, 0, words(7, 0, 16)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.settle()
	b := otherNode(h)
	bfh := b.open(ino).Fh
	b.ok(b.send(lk(fuseproto.OpSetlkw, ino, bfh, 2, 0, wholeFile, fuseproto.LockWrite, false)))
	b.ok(b.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize | fuseproto.AttrFh, Fh: bfh, Size: 0}}))
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 2, 0, wholeFile, fuseproto.LockUnlock, false)))
	b.settle()
	purge, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
	h.apply(&meta.Txn{Ops: []meta.Op{meta.Delete(purge)}})
	h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize | fuseproto.AttrFh, Fh: fh, Size: 16}}))
	if got := h.attr(ino).Size; got != 16 {
		t.Fatalf("after ftruncate(16) under the lock the store holds size %d, want 16", got)
	}
}
