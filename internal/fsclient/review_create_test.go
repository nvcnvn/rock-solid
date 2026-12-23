package fsclient

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// An open with O_CREAT and O_TRUNC of a file there, beside a stat, whose owner fails before any one or two of
// its steps, or whose daemon restarts before one, answers served one at a time. Another node writes 5 bytes
// as soon as the cut landed: no second cut may take them, and a handle given must be one the last owner heard of.
func TestReviewACreateWithAFailureAtEachStep(t *testing.T) {
	const later = 5
	runs, answered, restarts := 0, 0, 0
	for _, restart := range []bool{false, true} {
		for first := 0; first < 40; first++ {
			for second := first; second < 40; second++ {
				h, ino := reviewFile(t)
				h.held = true
				rq := fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: 0o100644, Flags: oTrunc | 1}
				u := h.send(rq)
				rq.Unique = u
				var stat uint64
				cuts, wrote, step, named := 0, false, 0, false
				reclaim := func() {
					named = slices.Contains(h.m.Reclaim(nil), ino)
					h.regs = nil
				}
				for ; !h.answered(u) && step < 400; step++ {
					if step == first && restart {
						h.reads, h.sent, h.openers, h.regs, stat = nil, nil, nil, nil, 0
						h.restart()
						u = h.resend(rq)
						restarts++
						continue
					}
					if step == first || step == second {
						reclaim()
					}
					switch {
					case len(h.openers) > 0:
						tok := h.openers[0].Token
						h.openers = h.openers[1:]
						h.m.OpenerDone(&h.ctx, tok, &Creds{Override: true}, &h.out)
					case len(h.sent) > 0:
						s := h.sent[0]
						h.sent = h.sent[1:]
						r := h.apply(s.Txn)
						if truncates(h, ino)(s.Txn) && r.FailedCheck < 0 && !r.Replayed {
							cuts++
						}
						if cuts > 0 && !wrote {
							a := h.attr(ino)
							if a.Size != 0 {
								t.Fatalf("the cut left %d bytes", a.Size)
							}
							a.Size, a.Mtime, a.Ctime, wrote = later, a.Mtime+1, a.Ctime+1, true
							h.setAttr(ino, a)
						}
						if stat == 0 {
							stat = h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
						}
						h.m.TxnDone(&h.ctx, s.Token, &r, nil, &h.out)
					case len(h.reads) > 0:
						rd := h.reads[0]
						h.reads = h.reads[1:]
						h.answerRead(rd)
					default:
						t.Fatalf("restart %v, failures at %d and %d: stuck at step %d", restart, first, second, step)
					}
					h.serve()
				}
				runs++
				if !h.answered(u) {
					t.Fatalf("restart %v, failures at %d and %d: no answer", restart, first, second)
				}
				errno, _ := h.reply(u)
				if errno == 0 {
					answered++
				} else {
					t.Errorf("restart %v, failures at %d and %d: errno %d after %d cuts", restart, first, second, errno, cuts)
				}
				if got := h.attr(ino).Size; wrote && got != later || cuts > 1 {
					t.Errorf("restart %v, failures at %d and %d: %d cuts, %d bytes left of another node's %d", restart, first, second, cuts, got, later)
				}
				registered := slices.ContainsFunc(h.regs, func(rd Read) bool { return rd.Reg == meta.RegOpen })
				if errno == 0 && !registered && !named {
					t.Errorf("restart %v, failures at %d and %d: a handle the last owner never heard of", restart, first, second)
				}
			}
		}
	}
	t.Logf("%d runs, %d answered with a handle, %d restarts", runs, answered, restarts)
}

// A CREATE registered again whose owner fails once more meanwhile still answers with what the last
// registration read.
func TestReviewACreateRegisteredTwiceAgainShowsAnotherNodesClose(t *testing.T) {
	h, ino := reviewFile(t)
	u, cut := h.openThere(oTrunc)
	h.m.Reclaim(nil)
	h.answerTxn(cut)
	h.serve()
	h.m.Reclaim(nil)
	h.closes(ino)
	stat := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
	stats := h.take()
	h.answerRead(stats[0])
	h.serve()
	h.reads = append(h.reads, stats[1:]...)
	h.held = false
	h.settle()
	h.ok(stat)
	if e := h.entry(u); e.Attr.Size != reviewSize {
		t.Errorf("the CREATE beside a stat answered size %d after a close of %d", e.Attr.Size, reviewSize)
	}
}

// A truncating CREATE parked in a lapse as its session is fenced fails EIO with the file cut, as every call in
// hand then may, and leaves no handle and no open.
func TestReviewACreateHeldOverAFence(t *testing.T) {
	h, ino := reviewFile(t)
	u, cut := h.openThere(oTrunc)
	h.m.left = 0
	h.answerTxn(cut)
	h.serve()
	h.settle()
	if h.answered(u) {
		t.Fatal("answered in the lapse")
	}
	handles := len(h.m.handles)
	h.m.SetSession(8, &h.out)
	h.m.left = meta.SessionLease
	h.m.Leased(&h.ctx, &h.out)
	h.held = false
	h.serve()
	h.settle()
	h.errno(u, EIO)
	if n := h.m.node(ino); len(h.m.handles) != handles || n.busy != nil || h.m.opens(n) != 0 || h.m.Pending() != 0 {
		t.Errorf("%d handles for %d, held %v, %d opens, %d requests", len(h.m.handles), handles, n.busy != nil, h.m.opens(n), h.m.Pending())
	}
	t.Logf("the file holds %d bytes", h.attr(ino).Size)
}
