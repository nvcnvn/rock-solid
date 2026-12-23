package fsclient

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// What the documents say of a late copy of a lock request: the lock it takes, which no process holds, keeps
// other nodes out until the session's next lock or unlock of the file.
func TestALateCopyOfALockIsHeldUntilTheSessionsNextLockOfTheFile(t *testing.T) {
	for _, flock := range []bool{true, false} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "db")
		b := otherNode(h)
		bfh := b.open(ino).Fh
		h.held = true
		h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, flock))
		for len(h.reads) > 0 {
			rd := h.reads[0]
			h.reads = h.reads[1:]
			h.answerRead(rd)
			h.serve()
		}
		sent := h.takeSent()
		if len(sent) != 1 {
			t.Fatalf("the lock sent %d Txns", len(sent))
		}
		late := *sent[0].Txn // copied, as the daemon builds later Txns in its memory
		late.Ops = slices.Clone(late.Ops)
		for i := range late.Ops {
			o := &late.Ops[i]
			o.Key, o.End, o.Value = bytes.Clone(o.Key), bytes.Clone(o.End), bytes.Clone(o.Value)
		}
		h.held = false
		h.answerTxn(sent[0])
		h.serve()
		if ks := lockKeys(h, ino); len(ks) != 1 {
			t.Fatalf("the lock left the keys %+v", ks)
		}
		h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, flock)))
		b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 2, 0, wholeFile, fuseproto.LockWrite, flock)))
		b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 2, 0, wholeFile, fuseproto.LockUnlock, flock)))
		if r := h.apply(&late); r.FailedCheck != -1 {
			t.Fatalf("the late copy took no lock: %+v", r)
		}
		for range 3 {
			b.errno(b.send(lk(fuseproto.OpSetlk, ino, bfh, 2, 0, wholeFile, fuseproto.LockWrite, flock)), EAGAIN)
		}
		h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, flock)))
		h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, flock)))
		b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 2, 0, wholeFile, fuseproto.LockWrite, flock)))
	}
}
