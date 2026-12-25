package chunkstore

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// A decision marker removes from the resend table what forget would, asked for each chunk of its list: over pools that split and lists of any
// chunks, with entries of the PG it split from, of its own and of halves it splits into later, from before its interval and since.
func TestADecisionForgetsWhatEachOfItsChunksWould(t *testing.T) {
	const chunks = 24
	removed := 0
	for seed := range uint64(300) {
		rng := core.NewRand(seed)
		var ev disklog.Event
		for i := range 60 {
			c, v := core.ChunkID{Volume: 1, Inode: 1, Index: uint32(rng.Below(chunks))}, MakeVersion(uint32(1+rng.Below(6)), uint32(1+rng.Below(4)))
			w := disklog.Entry{Kind: disklog.EntryWriter, Pool: testPool, Chunk: c, Version: v, Length: 1 << rng.Below(5), Session: 1 + rng.Below(3), Incarnation: 1, Request: uint64(i) + 1, Oldest: 1, Last: true}
			ev.Entries = append(ev.Entries, w)
		}
		pgs, in := uint32(1)<<rng.Below(4), uint32(2+rng.Below(5))
		pg := uint32(rng.Below(uint64(pgs)))
		var list []disklog.Entry
		for range rng.Below(12) {
			c := core.ChunkID{Volume: 1, Inode: 1, Index: uint32(rng.Below(chunks))}
			if core.PGIndexOf(c.Hash(), pgs) == pg {
				list = append(list, disklog.MissingEntry(testPool, c, MakeVersion(uint32(rng.Below(6)), 2), in))
			}
		}
		table := func(end func(x *Index)) (keys []byte, n int) {
			x := newIndex(t)
			if err := x.Apply(&ev); err != nil {
				t.Fatal(err)
			}
			end(x)
			x.tree.Iter(&x.it)
			for ok := x.it.SeekGE(x.resendPrefix(nil, testPool, 0, 0)); ok && bytes.HasPrefix(x.it.Key(), x.resendPrefix(nil, testPool, 0, 0)[:8]); ok = x.it.Next() {
				keys, n = append(append(keys, x.it.Key()...), x.it.Value()...), n+1
			}
			return keys, n
		}
		_, all := table(func(*Index) {})
		want, left := table(func(x *Index) {
			for _, m := range list {
				x.forget(m.Pool, m.Chunk, m.Version, in)
			}
		})
		got, _ := table(func(x *Index) {
			if err := x.Apply(&disklog.Event{Kind: disklog.Durable, LSN: 9, Entries: append(slices.Clone(list), disklog.DecisionEntry(testPool, pg, pgs, in))}); err != nil {
				t.Fatal(err)
			}
		})
		removed += all - left
		if !bytes.Equal(got, want) {
			t.Fatalf("seed %d: the decision of PG %d of %d in interval %d on %d chunks leaves %d bytes of the table, each chunk by itself %d", seed, pg, pgs, in, len(list), len(got), len(want))
		}
	}
	if removed < 300 {
		t.Fatalf("%d entries removed over all runs: the lists meet too few", removed)
	}
}
