package chunkstore

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// The pages of a PG, of any size, are its whole answer cut in pieces no longer than asked for: chunks the index holds and
// chunks only a gated write or a version in doubt names, before, between and behind them, some writes held in part, some copies recovered
// above what they map whole, and every other store past a lost record.
func TestPagesOfAnySizeAddUpToTheWholeAnswer(t *testing.T) {
	stores, onlyOutside, torn, floored, lost := 0, 0, 0, 0, 0
	for seed := range uint64(60) {
		r := core.NewRand(seed + 1)
		h := newHarness(t, testConfig())
		pgs := uint32(1) << r.Below(3)
		for i := range uint32(4 + r.Below(24)) {
			c := core.ChunkID{Volume: 1, Inode: core.InodeID(i) + 1}
			in := r.Below(3) != 0
			if in {
				x := Chunk{Version: MakeVersion(1, 2), Whole: MakeVersion(1, uint32(1+r.Below(2)))}
				if r.Below(4) == 0 {
					x.Listed, x.ListedIn = MakeVersion(1, 2), 2
				} else if r.Below(4) == 0 {
					x.Recovered = MakeVersion(1, 2)
					floored++
				}
				h.s.ix.putChunk(testPool, c, x)
			}
			if r.Below(3) == 0 {
				h.gated(c, 0, fill(core.BlockSize, 7), 3)
			} else if r.Below(3) == 0 {
				h.s.doubt = append(h.s.doubt, item{entry: disklog.Entry{Kind: disklog.EntryWrite, Pool: testPool, Chunk: c, Version: MakeVersion(3, 9)}})
			} else {
				continue
			}
			if !in {
				onlyOutside++
			}
		}
		h.settle()
		for i := range h.s.chunks {
			if cs := &h.s.chunks[i]; cs.live && len(cs.pending) > 0 && r.Below(3) == 0 {
				h.s.ops[cs.pending[len(cs.pending)-1]].torn = true
				torn++
			}
		}
		if seed%2 == 1 {
			h.s.ix.MarkLost(0)
			for i := range uint32(8) {
				h.s.ix.KeepLost(testPool, core.ChunkID{Volume: 1, Inode: core.InodeID(3*i) + 1}, MakeVersion(1, 3))
			}
			h.s.lost.after = h.s.ix.Lost(nil)
		}
		stores++
		for pg := range pgs {
			want, wantDecided, err := h.s.PeerState(testPool, pg, pgs, nil)
			if err != nil {
				t.Fatal(err)
			}
			if h.s.LostPG(testPool, pg, pgs) {
				lost++
			}
			wantImages := h.s.Images(testPool, pg, pgs, want, nil)
			for size := 1; size <= len(want)+1; size++ {
				var got []ChunkPeer
				var images []ChunkVersion
				var after *core.ChunkID
				for n := 0; ; n++ {
					page, decided, more, err := h.s.PeerPage(testPool, pg, pgs, after, size, nil)
					if err != nil || decided != wantDecided || len(page) > size || more && len(page) == 0 || n > len(want)+1 {
						t.Fatalf("seed %d, PG %d of %d, pages of %d: page %d has %d chunks, more %v, decided %d: %v", seed, pg, pgs, size, n, len(page), more, decided, err)
					}
					got, images = append(got, page...), h.s.Images(testPool, pg, pgs, page, images)
					if !more {
						break
					}
					c := page[len(page)-1].Chunk
					after = &c
				}
				if !slices.Equal(got, want) || fmt.Sprint(images) != fmt.Sprint(wantImages) {
					t.Fatalf("seed %d, PG %d of %d, pages of %d: put together\n%+v\nwant\n%+v", seed, pg, pgs, size, got, want)
				}
			}
		}
	}
	t.Logf("%d stores, %d chunks only a gated write or a doubt names, %d writes torn, %d copies recovered above their whole version, %d PGs lost", stores, onlyOutside, torn, floored, lost)
	if min(onlyOutside, torn, floored, lost) == 0 {
		t.Error("the stores show too little")
	}
}
