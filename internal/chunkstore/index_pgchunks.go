package chunkstore

import (
	"encoding/binary"
	"math"
	"math/bits"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// PGChunks appends to dst, in key order, each chunk of PG pg of the pool's pgs PGs that the disk
// logged or lists, seeking past the rest of each chunk's maps once it shows a block: a PG's chunks are one key range.
func (x *Index) PGChunks(dst []ChunkPeer, pool core.PoolID, pg, pgs uint32) []ChunkPeer {
	dst, _ = x.pgChunks(dst, pool, pg, pgs, nil, math.MaxInt)
	return dst
}

// pgChunks is PGChunks for at most limit chunks, those behind after unless it is nil; more says it stopped at the limit.
func (x *Index) pgChunks(dst []ChunkPeer, pool core.PoolID, pg, pgs uint32, after *core.ChunkID, limit int) (_ []ChunkPeer, more bool) {
	shift := 64 - bits.TrailingZeros32(pgs)
	x.lo = binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint32(x.lo[:0], uint32(pool)), uint64(pg)<<shift)
	if after != nil {
		x.lo = after.AppendTo(binary.BigEndian.AppendUint64(x.lo[:4], after.Hash()))
		increment(x.lo)
	}
	x.tree.Iter(&x.it)
	for ok := x.it.SeekGE(x.lo); ok; {
		k := x.it.Key()
		if len(k) < chunkKeySize || core.PoolID(binary.BigEndian.Uint32(k)) != pool || binary.BigEndian.Uint64(k[4:])>>shift != uint64(pg) {
			break
		}
		x.hi = append(x.hi[:0], k[:chunkKeySize]...)
		if ch, ok := decodeChunk(x.it.Value()); len(k) == chunkKeySize && ok && (ch.Version != 0 || ch.ListedIn != 0) {
			if limit--; limit < 0 {
				return dst, true
			}
			dst = append(dst, ChunkPeer{Chunk: core.ChunkIDFromBytes([core.ChunkIDSize]byte(k[12:])), Whole: ch.Whole, Logged: ch.Version,
				Listed: ch.ListedIn != 0, Kept: ch.Listed, Empty: ch.Whole != 0 && emptyAfter(&x.it, x.hi)})
			if c := &dst[len(dst)-1]; x.Unserved(pool, c.Chunk, ch) {
				c.Doubt = ch.Listed
			}
		}
		if !increment(x.hi) {
			break
		}
		ok = x.it.SeekGE(x.hi)
	}
	return dst, false
}
