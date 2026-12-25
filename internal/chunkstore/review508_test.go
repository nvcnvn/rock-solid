package chunkstore

import (
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A waits as untaken, the pool gets room, and B to the same bytes goes at once: which one stands, once both ended.
func TestReviewOrderOfAWaitingWriteAndALaterOne(t *testing.T) {
	for _, plant := range []clientPlants{{}, {keepUntaken: true}} {
		c := newRCluster(t, rtable(4, 2))
		m := newMountClient(c, 1, plant)
		ch := chunkIn(pg0, 4, 0)
		c.unheardFull(true)
		m.write(ch)
		c.runFor(2 * sec)
		c.unheardFull(false)
		m.write(ch)
		m.finish(ch)
		t.Logf("IDs kept %v: the chunk reads write %d of 2, error %v", plant.keepUntaken, c.readNow(pg0, ch, 0, 1)[0], m.err)
	}
}

// Many writes wait; how long after the pool has room the last ends, and whether each ended once, OK.
func TestReviewManyWaitingWritesAllEnd(t *testing.T) {
	for _, plant := range []clientPlants{{}, {keepUntaken: true}} {
		h := newPlantedTClient(t, rtable(2, 2), plant)
		const n = 6000
		for i := range n {
			h.write(uint64(i+1), offIn(uint32(i%2))+uint64(i/2%1000)*core.BlockSize, []byte("w"))
		}
		untaken := Response{Kind: KindReply, Status: StatusUntaken, Epoch: h.c.Epoch(), Interval: 1}
		// serve answers each send in turn as a node does, probes too.
		serve := func(rp Response) {
			for len(h.sent) > 0 {
				as := h.sent
				h.sent = nil
				for _, a := range as {
					switch Kind(a.Msg.Body[1]) {
					case KindWrite:
						h.answer(a, rp)
					case KindRead:
						h.answer(a, Response{Kind: KindReadReply, Status: StatusRefused, Epoch: h.c.Epoch(), Interval: 1})
					}
				}
			}
		}
		start := time.Now()
		for range 5 {
			serve(untaken)
			h.at(h.ctx.Now + ClientRetryMax)
		}
		spent := time.Since(start)
		pend := h.c.Pending()
		room := h.ctx.Now
		for h.c.Pending() > 0 && h.ctx.Now < room+100*sec {
			serve(Response{Kind: KindReply, Version: MakeVersion(1, 1)})
			h.at(h.ctx.Now + ClientRetryAfter)
		}
		ends := map[uint64]int{}
		for _, d := range h.done {
			ends[d.Token]++
			if d.Status != StatusOK {
				t.Errorf("%+v", d)
			}
		}
		t.Logf("IDs kept %v: %d waited, %d ended, %d completions, the last %d ms after room came; 5 rounds of refusals took %v", plant.keepUntaken, pend, len(ends), len(h.done), (h.ctx.Now-room)/1000, spent)
	}
}

// What one write beside many that wait costs the client.
func BenchmarkReviewWriteBesideWaiting(b *testing.B) {
	for _, x := range []struct {
		name string
		n    int
		p    clientPlants
	}{{"none", 0, clientPlants{}}, {"3000", 3000, clientPlants{}}, {"3000kept", 3000, clientPlants{keepUntaken: true}}} {
		b.Run(x.name, func(b *testing.B) {
			h := newPlantedTClient(b, rtable(2, 2), x.p)
			for i := range x.n {
				h.write(uint64(i+1), offIn(0)+uint64(i%1000)*core.BlockSize, []byte("w"))
			}
			_, as := h.updates()
			for _, a := range as {
				h.answer(a, Response{Kind: KindReply, Status: StatusUntaken, Epoch: h.c.Epoch(), Interval: 1})
			}
			h.updates()
			b.ResetTimer()
			b.ReportAllocs()
			for i := range b.N {
				h.write(uint64(1<<20+i), offIn(1), []byte("x"))
				h.ok()
				h.done = h.done[:0]
			}
		})
	}
}
