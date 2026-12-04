package chunkstore

import "github.com/nvcnvn/rock-solid/internal/core"

// HeldChunks appends to dst each chunk of pool the disk holds data of: logged in the index, or
// pending with no logged version, as a restart leaves a write until peering settles it.
func (s *Store) HeldChunks(dst []core.ChunkID, pool core.PoolID) []core.ChunkID {
	for _, c := range s.ix.PGChunks(nil, pool, 0, 1) {
		if c.Logged != 0 {
			dst = append(dst, c.Chunk)
		}
	}
	for i := range s.chunks {
		if cs := &s.chunks[i]; cs.live && cs.pool == pool && len(cs.pending) > 0 {
			if ch, _ := s.ix.Chunk(pool, cs.id); ch.Version == 0 {
				dst = append(dst, cs.id)
			}
		}
	}
	return dst
}
