package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A dead daemon's unlock Txn can reach the metastore after its successor settled the key, served
// the resent unlock and granted another owner the same mode: a stale chunk flush is refused by
// the incarnation fence, but a lock Txn carries neither an incarnation nor a replay key, so the
// stale delete frees the key the new holder relies on and another node takes the file too.
func TestAPredecessorsLateUnlockLeavesTheSuccessorsKey(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	hs, ls := h.m.Handles(nil), h.m.Locks(nil)
	h.held = true
	unlock := lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false)
	unlock.Unique = h.send(unlock)
	if len(h.sent) != 1 {
		t.Fatalf("the unlock sent %d Txns, want its Unlock", len(h.sent))
	}
	late := h.sent[0].Txn
	h.held = false
	h.successor(hs, ls)

	h.ok(h.resend(unlock))
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 2, 0, wholeFile, fuseproto.LockWrite, false)))
	h.apply(late)
	if ks := lockKeys(h, ino); len(ks) != 1 {
		t.Errorf("owner 2 holds the file exclusive over keys %+v", ks)
	}
	b := otherNode(h)
	b.errno(b.send(lk(fuseproto.OpSetlk, ino, b.open(ino).Fh, 3, 0, wholeFile, fuseproto.LockWrite, false)), EAGAIN)
}
