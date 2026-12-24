package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// The kernel writes a mapping's page back, which no call of the lock's holder waits for, and the WRITE's
// raise is on its way when the holder unlocks. models/sessions/sessions_txn.tla (UnlockWaitsTxns) has the
// unlock wait for every Txn of its daemon: the key is free only once the raise was answered.
func TestReviewAnUnlockWaitsForTheRaiseOfAWriteback(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "log")
	h.appendTo(ino, fh, 0, "base")
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	h.held = true
	h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Offset: 3 * core.ChunkSize, Size: 4, Data: []byte("page"), OpFlags: fuseproto.WriteCache})
	raise := h.until(func(*meta.Txn) bool { return true })
	if raise.Txn == nil {
		t.Fatal("the WRITE sent no raise")
	}
	u := h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false))
	h.until(never)
	if n := h.keys(ino, meta.InodeLock); n == 0 {
		before := h.attr(ino)
		h.answerTxn(raise)
		t.Errorf("the unlock (answered: %v) freed the key with the raise on its way, which then took the file's allocation from %d to %d chunks", h.replied(u), before.AllocEnd, h.attr(ino).AllocEnd)
	}
}
