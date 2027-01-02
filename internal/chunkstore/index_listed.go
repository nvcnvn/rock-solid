package chunkstore

import (
	"encoding/binary"
	"fmt"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/lsm"
)

// recovered applies recovery's end: the chunk is whole at its version, and a missing-list entry
// for it from a peering no later than the version's interval is removed, recovery being the only
// thing that removes one.
func (x *Index) recovered(e *disklog.Entry, lsn uint64) {
	x.endLost(e, lsn)
	ch, _ := x.Chunk(e.Pool, e.Chunk)
	ch.Version, ch.Whole, ch.Recovered = e.Version, e.Version, e.Version
	if ch.ListedIn <= e.Interval || x.plant != nil && x.plant.recoveredClearsLater {
		ch.Listed, ch.ListedIn, ch.Ahead = 0, 0, false
	}
	x.putChunk(e.Pool, e.Chunk, ch)
}

// caughtDown ends chunk c's listing once replay settled the decision that made it, or starts past it, if the disk was listed only as its copy
// was ahead and now holds exactly the version it is listed for: it is that version's whole copy, and serves it. One that holds a write
// of an interval after the decision's caught down before: a listed chunk takes none, so the index replay started from is newer than the
// decision. A write of the decision's own interval says nothing, as it may be what the decision dropped.
func (x *Index) caughtDown(pool core.PoolID, c core.ChunkID) {
	ch, ok := x.Chunk(pool, c)
	if !ok || !ch.Ahead || ch.Whole != ch.Version || x.plant != nil && x.plant.aheadStaysListed {
		return
	}
	if since := intervalOf(ch.Version) > ch.ListedIn; !since && (ch.Version != ch.Listed || ch.Recovered > ch.Listed) {
		return
	}
	ch.Listed, ch.ListedIn, ch.Ahead = 0, 0, false
	x.putChunk(pool, c, ch)
}

// LoadedChunks reports, as lsm.ErrMalformed, the first chunk entry of a loaded index that does not decode, and ends each
// ahead listing the checkpoint holds caught down, as replay may start past the decision that made it.
func (x *Index) LoadedChunks() error {
	var ahead []PoolChunk
	x.tree.Iter(&x.it)
	for ok := x.it.SeekGE(nil); ok; ok = x.it.Next() {
		k, v := x.it.Key(), x.it.Value()
		if len(k) != chunkKeySize {
			continue
		}
		ch, ok := decodeChunk(v)
		if !ok {
			return fmt.Errorf("%w: chunk %x: entry %x", lsm.ErrMalformed, k, v)
		}
		if ch.Ahead {
			ahead = append(ahead, PoolChunk{core.PoolID(binary.BigEndian.Uint32(k)), core.ChunkIDFromBytes([core.ChunkIDSize]byte(k[12:]))})
		}
	}
	for _, c := range ahead {
		x.caughtDown(c.Pool, c.Chunk)
	}
	return nil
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
