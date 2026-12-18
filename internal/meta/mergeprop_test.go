package meta

import (
	"math/bits"
	"math/rand/v2"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// punchedSet is the chunks below 64 p punches.
func punchedSet(p Purge) (s uint64) {
	for k := range p.Count() {
		s |= 1 << p.Chunk(k)
	}
	return s
}

// randomPurge is a trimmed entry that punches something, starting at or below most.
func randomPurge(rng *rand.Rand, most uint64) (Purge, bool) {
	start := rng.Uint64N(most + 1)
	end := start/core.ChunkSize + 1 + rng.Uint64N(8)
	if end > 60 {
		return Purge{}, false
	}
	p := Purge{Start: start, End: end}
	if rng.IntN(2) == 0 {
		lo := start/core.ChunkSize + rng.Uint64N(end-start/core.ChunkSize)
		p.HoleLo, p.HoleHi = lo, lo+1+rng.Uint64N(end-lo)
	}
	p = p.trim()
	return p, !p.empty()
}

// TestMergedEntriesPunchEveryOwedChunkAndNoHoleChunkFromInside feeds random truncates (each starting
// at or below the last, as a new entry lies at or below the size and a pending one past it) and
// purger progress, in both merge orders, and checks the entry against the exact chunk set owed:
// every owed chunk is still punched (no leak), a punch from inside a chunk only lands on an owed
// chunk (no zero block in a hole), and nothing below the size is punched (no data loss).
func TestMergedEntriesPunchEveryOwedChunkAndNoHoleChunkFromInside(t *testing.T) {
	for seed := range uint64(20000) {
		rng := rand.New(rand.NewPCG(seed, 0))
		var e Purge
		var have bool
		var owed uint64
		size := uint64(40 * core.ChunkSize)
		flip := seed%2 == 1
		for step := 0; step < 12; step++ {
			if have && rng.IntN(3) == 0 {
				k := 1 + rng.Uint64N(e.Count())
				for i := range k {
					owed &^= 1 << e.Chunk(i)
				}
				if k == e.Count() {
					have = false
				} else {
					e = e.From(k)
				}
			} else {
				q, ok := randomPurge(rng, size)
				if !ok {
					continue
				}
				size = q.Start
				owed |= punchedSet(q)
				switch {
				case !have:
					e = q
				case flip:
					e = e.Merge(q)
				default:
					e = q.Merge(e)
				}
				have = true
			}
			if !have {
				if owed != 0 {
					t.Fatalf("seed %d step %d: no entry left but chunks %b owed", seed, step, owed)
				}
				continue
			}
			got := punchedSet(e)
			if lost := owed &^ got; lost != 0 {
				t.Fatalf("seed %d step %d: entry %+v leaks chunk %d (owed %b, punches %b)", seed, step, e, bits.TrailingZeros64(lost), owed, got)
			}
			if c := e.Start / core.ChunkSize; e.Start%core.ChunkSize != 0 && e.Chunk(0) == c && owed&(1<<c) == 0 {
				t.Fatalf("seed %d step %d: entry %+v punches chunk %d from inside, owed by no entry (owed %b)", seed, step, e, c, owed)
			}
			if e.Start < size {
				t.Fatalf("seed %d step %d: entry %+v starts below the size %d", seed, step, e, size)
			}
		}
	}
}
