package chunkstore

import (
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// recovered applies recovery's end: the chunk is whole at its version, and a missing-list entry
// for it from a peering no later than the version's interval is removed, recovery being the only
// thing that removes one.
func (x *Index) recovered(e *disklog.Entry) {
	ch, _ := x.Chunk(e.Pool, e.Chunk)
	ch.Version, ch.Whole, ch.Recovered = e.Version, e.Version, e.Version
	if ch.ListedIn <= e.Interval || x.plant != nil && x.plant.recoveredClearsLater {
		ch.Listed, ch.ListedIn, ch.Ahead = 0, 0, false
	}
	x.putChunk(e.Pool, e.Chunk, ch)
}

// caughtDown ends chunk c's listing once replay settled the decision that made it, if the disk was listed only as its copy
// was ahead and now holds exactly the version it is listed for: it is that version's whole copy, and serves it.
func (x *Index) caughtDown(pool core.PoolID, c core.ChunkID) {
	ch, ok := x.Chunk(pool, c)
	if !ok || !ch.Ahead || ch.Whole != ch.Listed || ch.Version != ch.Listed || ch.Recovered > ch.Listed || x.plant != nil && x.plant.aheadStaysListed {
		return
	}
	ch.Listed, ch.ListedIn, ch.Ahead = 0, 0, false
	x.putChunk(pool, c, ch)
}

// recoveryDropped takes back chunk c's recovery to version, if its last was, once the store drops
// that version: replay applied the recovered entry before the decision that dropped the recovery's
// held writes, so their blocks never mapped, and the disk holds the chunk whole at no version the
// recovery reached or the blocks it replaced.
func (x *Index) recoveryDropped(pool core.PoolID, c core.ChunkID, version uint64) {
	ch, ok := x.Chunk(pool, c)
	if !ok || ch.Recovered != version {
		return
	}
	ch.Recovered = 0
	if ch.Whole == version {
		ch.Whole = 0
	}
	if ch.Version == version {
		ch.Version, ch.Whole = 0, 0
	}
	x.putChunk(pool, c, ch)
}
