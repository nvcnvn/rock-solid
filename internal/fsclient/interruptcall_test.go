package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A process truncates a file under its lock, and a signal interrupts the call while its Txn is on its way.
// The call returns only once the Txn was answered, so what the lock's next holder sees changes no more.
// Planted (interruptsCalls), it returns EINTR at once, the process unlocks, and the truncate lands under
// the next holder.
func TestAnInterruptedTruncateReturnsOnceItsTxnLanded(t *testing.T) {
	for _, plant := range []bool{false, true} {
		h := newMount(t, Config{})
		h.m.plant.interruptsCalls = plant
		ino, fh := h.create(meta.RootInode, "log")
		h.appendTo(ino, fh, 0, "base")
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))

		h.held = true
		cut := h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize}})
		txn := h.until(truncates(h, ino))
		if txn.Txn == nil {
			t.Fatal("the truncate sent no Txn")
		}
		h.send(fuseproto.Request{Opcode: fuseproto.OpInterrupt, Interrupted: cut})
		returned := h.replied(cut)
		if !returned {
			h.answerTxn(txn)
			h.until(never)
			h.ok(cut)
		}
		h.held = false
		h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false)))

		b := otherNode(h)
		b.entry(b.lookup(meta.RootInode, "log"))
		bfh := b.open(ino).Fh
		b.ok(b.send(lk(fuseproto.OpSetlkw, ino, bfh, 2, 0, wholeFile, fuseproto.LockWrite, false)))
		seen := b.getattrSize(ino)
		if returned {
			h.apply(txn.Txn)
		}
		if now := h.attr(ino).Size; (now != seen) != plant {
			t.Errorf("planted %v: the lock's next holder saw %d bytes, and the file then holds %d", plant, seen, now)
		}
	}
}
