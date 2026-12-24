package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// benchFlight: flight writes of size bytes are kept in flight to one node, which answers the oldest each time, and a probe at once.
func benchFlight(b *testing.B, flight, size int, read bool) {
	h := newTClient(b, rtable(1, 2))
	h.ctx.Pool = sim.NewPool(512<<20, 0)
	data := make([]byte, size)
	var q, pr []core.Action
	take := func() {
		for _, a := range h.out.Actions {
			if a.Kind != core.ActNetSend {
				continue
			}
			switch Kind(a.Msg.Body[1]) {
			case KindRead:
				if !read {
					pr = append(pr, a)
					break
				}
				q = append(q, a)
			case KindWrite:
				q = append(q, a)
			}
		}
		h.out.Reset()
	}
	n := uint64(0)
	issue := func() {
		n++
		var err error
		if off := n % 1000 * uint64(size); read {
			err = h.c.Read(&h.ctx, n, testFile, off, uint32(size), &h.out)
		} else {
			err = h.c.Write(&h.ctx, n, testFile, off, data, false, &h.out)
		}
		if err != nil {
			b.Fatal(err)
		}
		take()
	}
	var ev core.Event
	answer := func(a *core.Action, rp Response) {
		rp.ID = core.RequestID(le.Uint64(a.Msg.Body[2:]))
		ev = core.Event{Kind: core.EvNetRecv, Peer: a.Peer}
		if read {
			ev.Msg.Buf, _ = h.ctx.Pool.Alloc(size)
		}
		ev.Msg.Len = uint16(len(AppendResponse(ev.Msg.Body[:0], &rp)))
		h.c.OnEvent(&h.ctx, &ev, &h.out)
		for _, d := range h.out.Done {
			if d.Buf != core.NoBuf && read {
				h.ctx.Pool.Free(d.Buf)
			}
		}
		take()
	}
	step := func() {
		h.ctx.Now++
		if len(pr) > 0 {
			a := pr[0]
			pr = pr[:copy(pr, pr[1:])]
			answer(&a, Response{Kind: KindReadReply, Status: StatusRefused, Interval: 1})
		}
		a := q[0]
		q = q[:copy(q, q[1:])]
		rp := Response{Kind: KindReply, Version: MakeVersion(1, 1)}
		if read {
			rp.Kind = KindReadReply
		}
		answer(&a, rp)
		issue()
	}
	for range flight {
		issue()
	}
	for range 3000 {
		step()
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		step()
	}
}

func BenchmarkFlight128x1MiB(b *testing.B)     { benchFlight(b, 128, 1<<20, false) }
func BenchmarkFlight128x4KiB(b *testing.B)     { benchFlight(b, 128, 4096, false) }
func BenchmarkFlight1x4KiB(b *testing.B)       { benchFlight(b, 1, 4096, false) }
func BenchmarkFlightRead128x1MiB(b *testing.B) { benchFlight(b, 128, 1<<20, true) }
func BenchmarkFlight3500x4KiB(b *testing.B)    { benchFlight(b, 3500, 4096, false) }

// BenchmarkArrivedNotOnTheLink is an answer to a send that an answer to a later one already took off a link of 3,000 sends.
func BenchmarkArrivedNotOnTheLink(b *testing.B) {
	l := linkSends{room: LinkRoom}
	for i := range 3000 {
		l.add(core.RequestID(i+10), 4096)
	}
	b.ReportAllocs()
	for b.Loop() {
		l.arrived(1, false)
	}
}
