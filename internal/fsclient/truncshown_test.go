package fsclient

import (
	"errors"
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// truncateShown has a node append size bytes it does not commit, another node truncate the file
// lower, and the first then truncate it to the size it shows, which is that of its own writes. It
// returns the size once each node drained and the purge ran, the first node's writes committed.
func truncateShown(t *testing.T, p plants, size uint64) uint64 {
	h := newMount(t, Config{})
	h.m.plant = p
	ino, fh := h.create(meta.RootInode, "f")
	other := otherNode(h)
	h.peers = []*mount{h, other}
	other.entry(other.lookup(meta.RootInode, "f"))
	ofh := other.open(ino).Fh
	other.ok(other.write(ino, ofh, 0, words(1, 0, int(size/2))))
	other.ok(other.sync(fuseproto.OpFlush, ino, ofh))
	truncate := func(h *mount, size uint64) uint64 {
		return h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: size}})
	}
	purge := func() {
		for _, m := range []*mount{h, other} {
			m.m.Drain(&m.ctx, h.ask(ino), &m.out)
			m.serve()
			m.settle()
		}
		key, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
		h.apply(&meta.Txn{Ops: []meta.Op{meta.Delete(key)}})
	}
	h.ok(h.write(ino, fh, 0, words(2, 0, int(size))))
	other.ok(truncate(other, size/4))
	h.held = true
	set := truncate(h, size)
	h.settle()
	purge()
	for h.held = false; h.pollOnce(); {
	}
	h.settle()
	h.held = false
	h.ok(set)
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	return other.getattrSize(ino)
}

func TestATruncateToTheSizeOfTheNodesOwnWritesSetsIt(t *testing.T) {
	if got := truncateShown(t, plants{}, 128); got != 128 {
		t.Errorf("the file is %d bytes after a truncate to 128 returned", got)
	}
}

// Planted truncShownSkipped, the truncate returns and the size is the other node's.
func TestATruncateToTheSizeShownSkippedIsLost(t *testing.T) {
	if got := truncateShown(t, plants{truncShownSkipped: true}, 128); got == 128 {
		t.Error("the planted bug went unseen")
	}
}

// The truncate to the size of the node's own writes is cut by a daemon restart, before its Txn lands or
// after: resent, it answers, and the file has the size it asked for.
func TestATruncateToTheShownSizeOutlivesARestart(t *testing.T) {
	for _, landed := range []bool{false, true} {
		t.Run(fmt.Sprintf("landed=%v", landed), func(t *testing.T) {
			h := newMount(t, Config{})
			ino, fh := h.create(meta.RootInode, "f")
			b := otherNode(h)
			h.peers = []*mount{h, b}
			b.appendClose(ino, 0, string(pattern(64)))
			h.ok(h.write(ino, fh, 0, pattern(128)))
			b.resize(ino, 32)
			h.m.Drain(&h.ctx, h.ask(ino), &h.out)
			h.serve()
			h.purgeNow(ino)
			h.ok(h.write(ino, fh, 0, pattern(128)))
			h.held = true
			req := fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 128}}
			u, s := sendTxnOf(h, func() uint64 { return h.send(req) })
			if landed {
				if r := h.apply(s.Txn); r.FailedCheck != -1 {
					t.Fatalf("%+v", r)
				}
			}
			hs := h.m.Handles(nil)
			h.restart()
			h.m.nextFh = 1 << 40
			h.m.adopt(hs, &h.out)
			h.reads, h.sent, h.held = nil, nil, false
			h.serve()
			req.Unique = u
			h.ok(h.resend(req))
			if s := h.attr(ino).Size; s != 128 {
				t.Errorf("the file is %d bytes after a truncate to 128 returned", s)
			}
			if s := b.sizeAnswered(ino); s != 128 {
				t.Errorf("another node's stat gives %d", s)
			}
		})
	}
}

// A truncate below the node's own uncommitted writes landed, and its answer is not there yet or never comes. An fsync
// or a write that raises the allocation, sent meanwhile, does not commit the size of the writes it cut.
func TestNoCommitUndoesTheNodesOwnTruncateBelowItsWrites(t *testing.T) {
	for _, lost := range []bool{false, true} {
		for _, raises := range []bool{false, true} {
			t.Run(fmt.Sprintf("lost=%v raises=%v", lost, raises), func(t *testing.T) {
				h := newMount(t, Config{})
				ino, fh := h.create(meta.RootInode, "f")
				h.ok(h.write(ino, fh, 0, pattern(100)))
				h.ok(h.sync(fuseproto.OpFsync, ino, fh))
				h.ok(h.write(ino, fh, 100, pattern(100)))
				h.held = true
				cut, s := sendTxnOf(h, func() uint64 {
					return h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 150}})
				})
				r := h.apply(s.Txn)
				if r.FailedCheck != -1 {
					t.Fatalf("%+v", r)
				}
				var next uint64
				if raises {
					next = h.write(ino, fh, 2*core.ChunkSize, pattern(8))
				} else {
					next = h.sync(fuseproto.OpFsync, ino, fh)
				}
				if len(h.sent) != 0 {
					t.Fatalf("a Txn of the file was sent before the truncate's was answered: %+v", h.sent[0].Txn)
				}
				if lost {
					h.m.TxnDone(&h.ctx, s.Token, nil, errors.New("lost"), &h.out)
				} else {
					h.m.TxnDone(&h.ctx, s.Token, &r, nil, &h.out)
				}
				h.serve()
				h.settle()
				h.m.Drain(&h.ctx, h.ask(ino), &h.out)
				h.serve()
				h.settle()
				h.purgeNow(ino)
				for i := 0; i < 5 && !h.replied(next); i++ {
					cs := h.chunks
					h.chunks = nil
					for _, c := range cs {
						h.answerChunk(c)
					}
					h.serve()
					h.settle()
					h.pollOnce()
				}
				if !h.replied(cut) {
					t.Fatal("the truncate has no answer")
				}
				h.ok(next)
				if a := h.attr(ino); a.Size != 150 {
					t.Errorf("the file is %d bytes after its node truncated it to 150", a.Size)
				}
			})
		}
	}
}

// A node truncates the file below its own writes, and another truncates it lower. Until the first is asked to drain it
// shows its own cut, but no fsync, sent before the drain or after, brings that size back over the other's.
func TestNoCommitRaisesTheNodesOwnTruncateOverALowerOne(t *testing.T) {
	for _, before := range []bool{false, true} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, pattern(100)))
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		h.ok(h.write(ino, fh, 100, pattern(100)))
		other := otherNode(h)
		other.entry(other.lookup(meta.RootInode, "f"))
		other.open(ino)
		cut := func(h *mount, size uint64) {
			h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: size}}))
		}
		cut(h, 150)
		cut(other, 40)
		if n := h.m.node(ino); shown(n).Size != 150 {
			t.Fatalf("the node shows size %d before its drain, so the test shows nothing", shown(n).Size)
		}
		h.held = true
		var fsync uint64
		if before {
			fsync = h.sync(fuseproto.OpFsync, ino, fh)
			h.settle()
			if h.replied(fsync) {
				t.Fatal("the fsync was answered with the truncate's purge pending")
			}
		}
		h.m.Drain(&h.ctx, h.ask(ino), &h.out)
		h.serve()
		h.settle()
		h.purgeNow(ino)
		if !before {
			fsync = h.sync(fuseproto.OpFsync, ino, fh)
		}
		h.settle()
		for i := 0; i < 5 && !h.replied(fsync) && h.pollOnce(); i++ {
		}
		h.ok(fsync)
		if a := h.attr(ino); a.Size != 40 {
			t.Errorf("fsync before the drain %v: the file has size %d, not 40", before, a.Size)
		}
	}
}

// A node that wrote and truncated under the file's lock shows, once it holds the lock again, the size another node's
// truncate under the lock set, asked to drain or not: its release left it no claim on its own. With freesFirst it keeps one.
func TestALockHandsOverATruncatesSize(t *testing.T) {
	for _, planted := range []bool{false, true} {
		h := newMount(t, Config{})
		h.m.plant.freesFirst = planted
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, pattern(100)))
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		other := otherNode(h)
		other.entry(other.lookup(meta.RootInode, "f"))
		otherFh := other.open(ino).Fh
		lock := func(h *mount, fh uint64, mode uint32) {
			h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, mode, false)))
		}
		cut := func(h *mount, size uint64) {
			h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: size}}))
		}
		lock(h, fh, fuseproto.LockWrite)
		h.ok(h.write(ino, fh, 100, pattern(100)))
		cut(h, 150)
		lock(h, fh, fuseproto.LockUnlock)
		lock(other, otherFh, fuseproto.LockWrite)
		cut(other, 40)
		lock(other, otherFh, fuseproto.LockUnlock)
		lock(h, fh, fuseproto.LockWrite)
		if size := h.getattrSize(ino); (size == 40) == planted {
			t.Errorf("freesFirst %v: under the lock the first node shows size %d; the other set 40 under it", planted, size)
		}
	}
}
