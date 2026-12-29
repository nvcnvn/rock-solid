package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A node whose change of its lock key landed, though the store's answer was an error, relies on the key no more: state in, one
// process holding a file's lock and another of its node waiting for it; events, the first lets go or downgrades, the store applies
// that and answers an error, and another node takes the lock; state out, no process of the node is given a lock that the other
// node's excludes, until that one is let go of.
func TestALockWhoseReleaseLandedUnansweredIsNotGivenOutAgain(t *testing.T) {
	for name, c := range map[string]struct {
		r     fuseproto.Request
		other uint32
	}{
		"close":     {fuseproto.Request{Opcode: fuseproto.OpFlush, LockOwner: 1}, fuseproto.LockWrite},
		"unlock":    {lk(fuseproto.OpSetlk, 0, 0, 1, 0, wholeFile, fuseproto.LockUnlock, false), fuseproto.LockWrite},
		"downgrade": {lk(fuseproto.OpSetlk, 0, 0, 1, 0, wholeFile, fuseproto.LockRead, false), fuseproto.LockRead},
	} {
		for _, err := range []error{meta.ErrHalted, meta.ErrMalformed} {
			t.Run(name+"/"+err.Error(), func(t *testing.T) {
				a := newMount(t, Config{})
				b := otherNode(a)
				ino, fh := a.create(meta.RootInode, "f")
				a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
				w := a.send(lk(fuseproto.OpSetlkw, ino, a.open(ino).Fh, 2, 0, wholeFile, fuseproto.LockWrite, false))
				a.held = true
				c.r.NodeID, c.r.Fh = ino, fh
				a.send(c.r)
				for len(a.sent) == 0 {
					rd := a.reads[0]
					a.reads = a.reads[1:]
					a.answerRead(rd)
					a.serve()
				}
				s := a.sent[0]
				a.sent = nil
				var res meta.Result
				if err := a.s.Apply(s.Txn, &res); err != nil || res.FailedCheck >= 0 {
					t.Fatal(err, res)
				}
				bh := b.open(ino).Fh
				b.ok(b.send(lk(fuseproto.OpSetlk, ino, bh, 3, 0, wholeFile, c.other, false)))
				a.m.TxnDone(&a.ctx, s.Token, nil, err, &a.out)
				a.serve()
				a.settle()
				for range 20 {
					if !a.pollOnce() {
						break
					}
				}
				if answered(a, w) {
					t.Fatalf("a process is given the lock while another node holds it: keys %+v", lockKeys(a, ino))
				}
				if name != "close" {
					u := a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false))
					for !answered(a, u) {
						a.settle()
						a.pollOnce()
					}
					a.errno(u, EAGAIN)
					return
				}
				b.ok(b.send(lk(fuseproto.OpSetlk, ino, bh, 3, 0, wholeFile, fuseproto.LockUnlock, false)))
				for !answered(a, w) && a.pollOnce() {
				}
				a.ok(w)
			})
		}
	}
}
