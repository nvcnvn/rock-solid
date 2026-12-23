package chunkstore

import (
	"fmt"
	"runtime"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
)

type reviewCost struct {
	r           *Replica
	ids         [][]core.ChunkID
	peak, start uint64
	take        time.Duration
	decide      time.Duration
}

func reviewHeap() uint64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

// newReviewCost is a primary of pgs PGs with chunks chunks each, disks 1 to 3 their members, and disk 4 of the past
// interval when silent, which peering must hear and never does. With empty, disk 3 holds nothing.
func newReviewCost(pgs uint32, chunks int, silent bool) *reviewCost {
	x := &reviewCost{}
	tbl := rtable(pgs, 2)
	x.ids = make([][]core.ChunkID, pgs)
	for i := uint64(1); ; i++ {
		c := core.ChunkID{Volume: 1, Inode: core.InodeID(i)}
		pg := core.PGIndexOf(c.Hash(), pgs)
		if len(x.ids[pg]) < chunks {
			x.ids[pg] = append(x.ids[pg], c)
		}
		if i%1024 == 0 {
			done := true
			for _, ids := range x.ids {
				done = done && len(ids) == chunks
			}
			if done {
				break
			}
		}
	}
	x.r = &Replica{cfg: ReplicaConfig{Disk: 1}, pager: pager{peerSizes: defaultPeerSizes}}
	for d := uint32(2); d <= 4; d++ {
		x.r.SetAddr(d, ReplicaLoop(d-1))
	}
	for i := range pgs {
		e := &tbl.Pools[0].PGs[i]
		e.Members, e.Interval, e.Activated = []Member{{Disk: 1}, {Disk: 2}, {Disk: 3}}, 2, 1
		if silent {
			e.Past = []PastInterval{{Interval: 1, MinLive: 1, Members: []Member{{Disk: 4}}}}
		}
		x.r.leads = append(x.r.leads, lead{pg: core.PGID{Pool: testPool, Index: i}, interval: 2, peer: &peering{id: core.RequestID(i + 1)}})
	}
	x.r.table = tbl
	for i := range x.r.leads {
		x.r.askPeers(i)
	}
	return x
}

func (x *reviewCost) run(empty bool) {
	x.start = reviewHeap()
	var out ReplicaOutput
	r := x.r
	now, idle := core.Tick(1), 0
	for round := 0; ; round++ {
		out.Reset()
		r.peerSend(&core.Context{Now: now}, &out)
		any := false
		for i := range r.leads {
			l := &r.leads[i]
			if l.peer == nil {
				continue
			}
			for _, g := range append([]gather(nil), l.peer.gathers...) {
				if !g.out || g.disk == 4 {
					continue
				}
				any = true
				ids := x.ids[l.pg.Index]
				if empty && g.disk == 3 {
					ids = nil
				}
				lo := int(g.page) * r.pager.page
				hi := min(lo+r.pager.page, len(ids))
				p := Peering{ID: l.peer.id, Run: 9, Page: g.page, Decided: 1, Last: hi == len(ids)}
				p.PG.PG, p.PG.Interval = l.pg, l.interval
				for _, c := range ids[min(lo, len(ids)):hi] {
					p.Chunks = append(p.Chunks, ChunkPeer{Chunk: c, Whole: MakeVersion(1, 1), Logged: MakeVersion(1, 1)})
					p.Images = append(p.Images, ChunkVersion{Chunk: c, Version: MakeVersion(1, 1)})
				}
				was := l.peer.decided
				at := time.Now()
				r.takePage(&core.Context{Now: now}, g.disk, &p, &out)
				if took := time.Since(at); l.peer.decided && !was {
					x.decide = max(x.decide, took)
				} else {
					x.take = max(x.take, took)
				}
			}
		}
		if round%8 == 0 || !any && idle < 2 {
			x.peak = max(x.peak, reviewHeap()-x.start)
		}
		for i := range r.leads {
			if l := &r.leads[i]; l.peer != nil && l.peer.decided {
				l.kept, l.peer = l.peer.kept, nil
			}
		}
		if any {
			idle = 0
		} else if now, idle = now+RetryAfter, idle+1; idle > 40 {
			return
		}
	}
}

// What a primary of a million chunks in 128 PGs holds at most as it peers them all at once.
func TestReviewMemoryOfPeeringAMillionChunks(t *testing.T) {
	for _, tc := range []struct {
		name          string
		empty, silent bool
	}{{"three whole members", false, false}, {"one an empty replacement", true, false}, {"a disk of the past interval silent", false, true}} {
		x := newReviewCost(128, 7812, tc.silent)
		x.run(tc.empty)
		t.Logf("%-40s peak %4d MB, after %4d MB, longest page %v, longest decision %v", tc.name, x.peak>>20, (reviewHeap()-x.start)>>20, x.take, x.decide)
		runtime.KeepAlive(x)
	}
}

func TestReviewDecidingOnePGIsOnePass(t *testing.T) {
	for _, n := range []int{7_812, 62_500, 250_000} {
		x := newReviewCost(1, n, false)
		x.run(true)
		t.Logf("PG of %7d chunks: longest page %v, decision in one pass %v", n, x.take, x.decide)
	}
}

func TestReviewReadingAPageAndLoggingAListAreOnePassEach(t *testing.T) {
	for _, n := range []int{7_812, 62_500, 250_000} {
		h := newHarness(t, testConfig())
		var list []ChunkVersion
		for i := range n {
			c := core.ChunkID{Volume: 1, Inode: core.InodeID(i) + 1}
			h.s.ix.putChunk(testPool, c, Chunk{Version: MakeVersion(1, 1), Whole: MakeVersion(1, 1)})
			list = append(list, ChunkVersion{Chunk: c, Version: MakeVersion(1, 1)})
		}
		var after *core.ChunkID
		var dst []ChunkPeer
		var page time.Duration
		pages := 0
		for more := true; more && pages < 40; pages++ {
			var err error
			at := time.Now()
			if dst, _, more, err = h.s.PeerPage(testPool, 0, 1, after, 800, dst[:0]); err != nil {
				t.Fatal(err)
			}
			h.s.Images(testPool, 0, 1, dst, nil)
			page = max(page, time.Since(at))
			c := dst[len(dst)-1].Chunk
			after = &c
		}
		at := time.Now()
		h.s.Persist(&h.ctx, 1, testPool, 0, 1, 2, list, nil, &h.out)
		took := time.Since(at)
		t.Log(fmt.Sprintf("PG of %7d chunks: longest page read %v, list handed to the log in one call %v", n, page, took))
	}
}

// What each event of a loop pays while PGs it leads wait for an answer: peerSend runs after every one, a client's write to
// another PG too.
func BenchmarkReviewPeerSendWhilePGsWait(b *testing.B) {
	for _, pgs := range []uint32{1, 32, 128, 512} {
		b.Run(fmt.Sprint(pgs), func(b *testing.B) {
			x := newReviewCost(pgs, 1, true)
			var out ReplicaOutput
			ctx := core.Context{Now: 1}
			for range 200 {
				x.r.peerSend(&ctx, &out)
			}
			b.ReportAllocs()
			for b.Loop() {
				out.Reset()
				x.r.peerSend(&ctx, &out)
			}
		})
	}
}
