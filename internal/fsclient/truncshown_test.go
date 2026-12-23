package fsclient

import (
	"fmt"
	"testing"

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
			m.m.Drain(&m.ctx, &meta.DrainAsk{Term: 1, ID: 1, Volume: vol, Inode: ino}, &m.out)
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
			h.m.Drain(&h.ctx, &meta.DrainAsk{Term: 1, ID: 1, Volume: vol, Inode: ino}, &h.out)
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
