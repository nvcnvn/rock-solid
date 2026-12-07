package chunkstore

import "testing"

// Seeds 24 and 57 of the primary-change run at min_live 1, where the primary, a chunk's one clean
// copy, would log a write beyond the members that list it as it goes down: the members' peering
// keeps a version the primary no longer holds clean, unfound with every disk kept, unless the write
// waits for their recovery (#116).
func TestPrimariesAtMinLiveOneKeepASourceOfEachChunk(t *testing.T) {
	t.Parallel()
	for _, seed := range []uint64{24, 57} {
		if _, err := runPrimaryRunAt(t, seed, nil, false, 1); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	}
}
