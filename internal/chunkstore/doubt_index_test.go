package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// The index keeps a chunk's newest version in doubt, and a chunk named after a lost record, across
// checkpoints, and a decision of the chunk's PG ends both, sparing the other PGs'.
func TestTheIndexKeepsAVersionInDoubtUntilItsPGDecides(t *testing.T) {
	x := newIndex(t)
	pg1 := core.PGID{Pool: testPool, Index: 1}
	a, b := chunkIn(pg0, 2, 0), chunkIn(pg1, 2, 0)
	x.KeepDoubt(testPool, a, 9)
	x.KeepDoubt(testPool, a, 5)
	x.KeepDoubt(testPool, b, 3)
	x.KeepLost(testPool, a, 7)
	x.KeepLost(testPool, b, 6)
	if err := x.Check(); err != nil {
		t.Fatal(err)
	}
	if got := x.Doubts(nil); len(got) != 2 || got[0].Chunk != a && got[1].Chunk != a {
		t.Fatalf("doubts %+v, want a and b", got)
	}
	ev := disklog.Event{Kind: disklog.Durable, Entries: []disklog.Entry{{Kind: disklog.EntryDecision, Pool: testPool, Owner: pg0.Index, Length: 2, Interval: 4}}}
	if err := x.Apply(&ev); err != nil {
		t.Fatal(err)
	}
	if got := x.Doubts(nil); len(got) != 1 || got[0].Chunk != b || got[0].Version != 3 {
		t.Fatalf("doubts after PG 0 decided: %+v, want b at 3 alone", got)
	}
	if got := x.Lost(nil); len(got) != 1 || got[0].Chunk != b || got[0].Version != 6 {
		t.Fatalf("lost chunks after PG 0 decided: %+v, want b at 6 alone", got)
	}
	x.KeepDoubt(testPool, b, 2)
	if got := x.Doubts(nil); got[0].Version != 3 {
		t.Fatalf("an older version replaced the newest in doubt: %+v", got)
	}
}

// Decision 4 lists a for a version never served, and names b's as the disk's own image. Only the listing keeps its version in doubt,
// and the next decision, an older build's with no such word, ends that though it lists a for the same version.
func TestTheWordThatAVersionWasNeverServedLastsUntilTheNextDecision(t *testing.T) {
	x := newIndex(t)
	a, b := chunkIn(pg0, 2, 0), chunkIn(pg0, 2, 1)
	lsn := uint64(0)
	decides := func(k uint32, es ...disklog.Entry) {
		t.Helper()
		lsn++
		for i := range es {
			es[i].Pool, es[i].Interval = testPool, k
		}
		es = append(es, disklog.Entry{Kind: disklog.EntryDecision, Pool: testPool, Owner: pg0.Index, Length: 2, Interval: k})
		if err := x.Apply(&disklog.Event{Kind: disklog.Durable, LSN: lsn, Entries: es}); err != nil {
			t.Fatal(err)
		}
		x.Pass(lsn)
	}
	unserved := func() bool {
		ch, _ := x.Chunk(testPool, a)
		return x.Unserved(testPool, a, ch)
	}
	lists := disklog.Entry{Kind: disklog.EntryMissing, Chunk: a, Version: MakeVersion(2, 9)}
	decides(4, lists, disklog.Entry{Kind: disklog.EntryImage, Chunk: a, Version: MakeVersion(2, 9)}, disklog.Entry{Kind: disklog.EntryImage, Chunk: b, Version: MakeVersion(2, 7)})
	if got := x.Doubts(nil); !unserved() || len(got) != 1 || got[0].Chunk != a || got[0].Version != MakeVersion(2, 9) {
		t.Fatalf("doubts %+v, never served %v: want a alone, at 2.9, listed as never served", got, unserved())
	}
	decides(5, lists)
	if got := x.Doubts(nil); unserved() || len(got) != 0 {
		t.Fatalf("after a decision without the word: doubts %+v, never served %v", got, unserved())
	}
	if x.KeepDoubt(testPool, a, MakeVersion(5, 1)); unserved() {
		t.Fatal("a later write that a replay left in doubt says that the version listed was never served")
	}
}
