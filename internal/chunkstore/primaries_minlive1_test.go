package chunkstore

import (
	"slices"
	"testing"
)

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

// stops reports whether losing disk d would stop a PG: leave an interval its peering needs with no up member on a disk
// not gone, which by design waits for an operator's give-up the run does not give.
func (r *primaryRun) stops(d uint32) bool {
	gone := func(x uint32) bool {
		return x == d || slices.ContainsFunc(r.a.rec.Disks(), func(rd RecordedDisk) bool { return rd.ID == x && rd.Gone })
	}
	for _, p := range r.c.table.Pools {
		if slices.ContainsFunc(p.PGs, func(e PGEntry) bool { return e.stopped(gone, gone) }) {
			return true
		}
	}
	return false
}
