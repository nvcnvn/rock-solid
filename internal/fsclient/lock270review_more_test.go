package fsclient

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// previousHolderWrote has another node take the whole-file write lock, write the counter's 8
// bytes, and let go, with h holding the file's size 0 from its create.
func previousHolderWrote(h *mount, ino uint64) *mount {
	b := otherNode(h)
	bfh := b.open(ino).Fh
	b.ok(b.send(lk(fuseproto.OpSetlkw, ino, bfh, 2, 0, wholeFile, fuseproto.LockWrite, false)))
	b.ok(b.write(ino, bfh, 0, words(1, 0, 8)))
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 2, 0, wholeFile, fuseproto.LockUnlock, false)))
	b.settle()
	return b
}

// A drain the owner asked of the holder's node, its attributes read before the previous holder
// let go and answered after the grant, leaves the read under the lock to fetch them again.
func TestReviewADrainFetchedBeforeTheGrantLeavesTheLockedReadToFetch(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "counter")
	b := otherNode(h)
	bfh := b.open(ino).Fh
	h.held = true
	h.m.Drain(&h.ctx, &meta.DrainAsk{Term: 1, Volume: vol, Inode: ino}, &h.out)
	h.serve()
	rds, kvs := h.reads, make([][]meta.KV, len(h.reads))
	for i, rd := range rds {
		kvs[i] = h.scanNow(rd)
	}
	h.reads, h.held = nil, false
	if len(rds) == 0 {
		t.Fatal("the drain sent no read")
	}
	b.ok(b.send(lk(fuseproto.OpSetlkw, ino, bfh, 2, 0, wholeFile, fuseproto.LockWrite, false)))
	b.ok(b.write(ino, bfh, 0, words(1, 0, 8)))
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 2, 0, wholeFile, fuseproto.LockUnlock, false)))
	b.settle()
	h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	for i, rd := range rds {
		h.m.ReadDone(&h.ctx, rd.Token, kvs[i], &h.out)
	}
	h.serve()
	if got := h.read(ino, fh, 0, 8); !bytes.Equal(got, words(1, 0, 8)) {
		t.Errorf("under the lock the file reads %x, not the previous holder's %x", got, words(1, 0, 8))
	}
}

// A write under the lock below the size the daemon held before the grant, after the previous
// holder on another node truncated the file to 0, is there for the next holder.
func TestReviewAWriteUnderTheLockAfterTheHoldersTruncateIsKept(t *testing.T) {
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
	h.ok(h.write(ino, fh, 0, words(1, 0, 8)))
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false)))
	h.settle()
	b.ok(b.send(lk(fuseproto.OpSetlkw, ino, bfh, 2, 0, wholeFile, fuseproto.LockRead, false)))
	b.ok(b.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}))
	if got := b.read(ino, bfh, 0, 64); !bytes.Equal(got, words(1, 0, 8)) {
		t.Fatalf("the next holder reads %x (store size %d), not the write under the lock %x", got, h.attr(ino).Size, words(1, 0, 8))
	}
}

// SEEK_HOLE and an O_APPEND write under the lock, no GETATTR before either, see the previous
// holder's 8 bytes.
func TestReviewSeekAndAppendUnderTheLockSeeThePreviousHolder(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "counter")
	previousHolderWrote(h, ino)
	h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	got := h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpLseek, NodeID: ino, Fh: fh, OpFlags: fuseproto.SeekHole}))
	if off := binary.LittleEndian.Uint64(got); off != 8 {
		t.Errorf("SEEK_HOLE answers %d, want 8", off)
	}
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Size: 4, Data: []byte("aaaa"), Flags: openAppend}))
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false)))
	h.settle()
	if a := h.attr(ino); a.Size != 12 {
		t.Errorf("after an append under the lock the store holds size %d, want 12", a.Size)
	}
}

// A punch under the lock of the previous holder's bytes zeroes them.
func TestReviewAPunchUnderTheLockZeroesThePreviousHoldersBytes(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "counter")
	previousHolderWrote(h, ino)
	h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	h.ok(h.fallocate(ino, fh, 0, 8, fuseproto.FallocPunchHole|fuseproto.FallocKeepSize))
	h.settle()
	if got := h.read(ino, fh, 0, 8); !bytes.Equal(got, make([]byte, 8)) {
		t.Errorf("after a punch the file reads %x, want zeroes", got)
	}
}
