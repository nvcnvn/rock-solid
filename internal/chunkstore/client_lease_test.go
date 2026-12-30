package chunkstore

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

func (h *tclient) lease(until core.Tick) {
	h.c.SetLease(&h.ctx, until, &h.out)
	h.take()
}

// A client holds a write back, the session's lease ends, and what held it back does: the write does not go. It goes once, when
// the lease runs again, or the owner's Abandon ends it. The writes sent before are sent again meanwhile, as they may be.
func TestAWriteHeldBackDoesNotGoOnceTheLeaseEnded(t *testing.T) {
	const leaseLeft = core.Tick(1_000_000)
	var next core.Action
	for _, c := range []struct {
		name string
		tbl  Table
		// hold makes write 1 wait, and end ends what it waits for.
		hold, end func(h *tclient)
	}{
		{"no room on the link", rtable(1, 2), func(h *tclient) {
			for i := range uint64(LinkRoom >> 20) {
				h.write(i+2, i<<20, bytes.Repeat([]byte{1}, 1<<20))
			}
			h.write(1, LinkRoom, []byte("held"))
		}, func(*tclient) {}},
		{"one write after a break", rtable(1, 2), func(h *tclient) {
			h.write(2, 0, []byte("first"))
			h.event(core.Event{Kind: core.EvPeerLost, Peer: core.NodeID{}})
			h.at(h.ctx.Now + ResendAfter)
			h.write(1, 4096, []byte("held"))
		}, func(*tclient) {}},
		{"no primary in the table", stopped(), func(h *tclient) {
			h.write(1, offIn(0), []byte("held"))
		}, func(h *tclient) {
			tbl := rtable(2, 2)
			tbl.Epoch++
			h.c.SetTable(&h.ctx, tbl, &h.out)
			h.take()
		}},
		{"its ID given up", rtable(1, 2), func(h *tclient) {
			h.c.window = 0
			h.write(1, 0, []byte("held"))
			_, as := h.updates()
			h.write(2, 4096, []byte("next"))
			h.answer(as[0], Response{Kind: KindReply, Status: StatusUntaken, Interval: 1})
			_, as = h.updates()
			next = as[0]
		}, func(h *tclient) { h.answer(next, Response{Kind: KindReply, Version: MakeVersion(1, 1)}) }},
	} {
		// first takes the sends, answering the probes, and reports how many are of the write held back.
		first := func(h *tclient) (n int) {
			for len(h.sent) > 0 {
				ps := h.probes()
				us, as := h.updates()
				for i := range us {
					if bytes.HasPrefix(h.ctx.Pool.Bytes(as[i].Msg.Buf)[us[i].Off%core.BlockSize:], []byte("held")) {
						n++
					}
				}
				for _, a := range ps {
					h.answer(a, readRefused())
				}
			}
			return n
		}
		held := func(t *testing.T) *tclient {
			h := newTClient(t, c.tbl)
			h.lease(h.ctx.Now + leaseLeft)
			c.hold(h)
			h.ctx.Now += leaseLeft
			c.end(h)
			for range 2 * ClientResendAfter / ClientRetryAfter {
				h.at(h.ctx.Now + ClientRetryAfter)
				if n := first(h); n != 0 {
					t.Fatalf("the write went with no lease left, at %d", h.ctx.Now)
				}
			}
			return h
		}
		t.Run(c.name+", renewed", func(t *testing.T) {
			h := held(t)
			h.lease(h.ctx.Now + leaseLeft)
			if n := first(h); n != 1 {
				t.Fatalf("the write went %d times once the lease ran again, want once", n)
			}
		})
		t.Run(c.name+", fenced", func(t *testing.T) {
			h := held(t)
			pending := h.c.Pending()
			h.done = nil
			h.c.Abandon(&h.ctx, &h.out)
			h.take()
			if len(h.sent) != 0 || len(h.done) != pending || h.c.Pending() != 0 {
				t.Fatalf("a fenced session's client sent %d, ended %d of %d and keeps %d", len(h.sent), len(h.done), pending, h.c.Pending())
			}
		})
	}
}

// A write sent under the lease and never answered is sent again though the lease ended: its first copy may arrive as late. A read
// goes too: it changes nothing, and who asked for it drops what it read.
func TestAWriteSentUnderTheLeaseGoesAgainAfterIt(t *testing.T) {
	h := newTClient(t, rtable(1, 2))
	h.lease(h.ctx.Now + 1)
	h.write(1, 0, []byte("w"))
	h.updates()
	h.at(h.ctx.Now + ClientResendAfter)
	if us, _ := h.updates(); len(us) != 1 {
		t.Fatalf("the write went %d times again, want once", len(us))
	}
	if err := h.c.Read(&h.ctx, 2, testFile, 0, core.BlockSize, &h.out); err != nil {
		t.Fatal(err)
	}
	h.take()
	if len(h.sent) != 1 || Kind(h.sent[0].Msg.Body[1]) != KindRead {
		t.Fatalf("with no lease left %d requests went, want the read", len(h.sent))
	}
}
