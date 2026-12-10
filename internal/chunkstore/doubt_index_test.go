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
