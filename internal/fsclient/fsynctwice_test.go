package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// An fsync that two daemons in a row committed and died before answering is answered 0 by the third, and so is a
// utimes, which commits the writes before it: state in, a write inside a synced file's size, so that no crash loses anything; events,
// the call, its commit stored and its answer lost, sent again to a successor, and to that one's; state out, success and a
// later mtime than before, or the one set.
func TestACommitResentAcrossTwoCrashesSucceeds(t *testing.T) {
	const set = 9_000_000_000
	for _, r := range []fuseproto.Request{
		{Opcode: fuseproto.OpFsync},
		{Opcode: fuseproto.OpSetattr, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMtime, Mtime: set / 1e9}},
	} {
		resentAcrossTwo(t, r, set)
	}
}

func resentAcrossTwo(t *testing.T, r fuseproto.Request, set int64) {
	t.Helper()
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(100)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.ok(h.write(ino, fh, 0, pattern(10)))
	was := h.attr(ino).Mtime
	r.NodeID, r.Fh = ino, fh
	send := h.send
	for range 2 {
		h.held = true
		r.Unique = send(r) &^ fuseproto.UniqueResend
		for landed := false; !landed; h.serve() {
			switch {
			case len(h.reads) > 0:
				rd := h.reads[0]
				h.reads = h.reads[1:]
				h.answerRead(rd)
			case len(h.sent) > 0:
				s := h.sent[0]
				h.sent = h.sent[1:]
				if res := h.apply(s.Txn); res.Replayed {
					h.m.TxnDone(&h.ctx, s.Token, &res, nil, &h.out)
				} else {
					landed = res.FailedCheck == -1
				}
			default:
				t.Fatalf("%v commits nothing", r.Opcode)
			}
		}
		h.held = false
		h.successor(h.m.Handles(nil), h.m.Locks(nil))
		send = h.resend
	}
	h.ok(h.resend(r))
	if a := h.attr(ino); a.Mtime <= was || a.Size != 100 || r.Opcode == fuseproto.OpSetattr && a.Mtime != set {
		t.Errorf("%v: the file is %d bytes, its mtime %d after %d", r.Opcode, a.Size, a.Mtime, was)
	}
}
