package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// An open(O_CREAT) without O_EXCL never fails EEXIST: another node makes the name before each of the create's
// Txns and removes it before the daemon reads it.
func TestReview476AnOpenWithOCreatNeverFailsEEXIST(t *testing.T) {
	h := newMount(t, Config{})
	h.create(meta.RootInode, "before") // The daemon then has inode numbers reserved.
	o := h.another()
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: 0o644, Flags: 0o101})
	for round := 1; !h.replied(u); round++ {
		h.untilTxn()
		if round <= 2 {
			o.create(meta.RootInode, "f")
		}
		s := h.sent
		h.sent = nil
		h.answerTxn(s[0])
		if round <= 2 {
			o.ok(o.unlink("f"))
		}
		h.serve()
		for len(h.sent) == 0 && !h.replied(u) && len(h.reads)+len(h.openers) > 0 {
			for _, p := range h.openers {
				h.m.OpenerDone(&h.ctx, p.Token, &Creds{}, &h.out)
			}
			h.openers = nil
			if len(h.reads) > 0 {
				rd := h.reads[0]
				h.reads = h.reads[1:]
				h.answerRead(rd)
			}
			h.serve()
		}
		t.Logf("round %d: answered %v", round, h.replied(u))
	}
	h.ok(u)
}
