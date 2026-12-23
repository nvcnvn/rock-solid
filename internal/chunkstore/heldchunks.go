package chunkstore

import (
	"math"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// HeldChunk is what a disk knows of a chunk: the newest Version it holds whole, 0 for none, whether
// that is a tombstone (Freed), whether it holds Data of any version, and the Newest version it knows
// of, above Version when the disk lacks it, MaxUint64 when lost log records may have named any.
type HeldChunk struct {
	Pool            core.PoolID
	Chunk           core.ChunkID
	Version, Newest uint64
	Freed, Data     bool
}

// HeldChunks appends to dst each chunk of pool the disk knows of: in the index, listed as missing,
// or pending, as a restart leaves every write and punch since the last checkpoint until peering
// settles it.
func (s *Store) HeldChunks(dst []HeldChunk, pool core.PoolID) []HeldChunk {
	from, at := len(dst), map[core.ChunkID]int{}
	chunk := func(c core.ChunkID) *HeldChunk {
		i, ok := at[c]
		if !ok {
			i, at[c] = len(dst), len(dst)
			dst = append(dst, HeldChunk{Pool: pool, Chunk: c})
		}
		return &dst[i]
	}
	for _, c := range s.ix.PGChunks(nil, pool, 0, 1) {
		h := chunk(c.Chunk)
		h.Version, h.Newest = c.Whole, max(c.Whole, c.Logged)
		h.Freed = c.Empty && c.Whole == c.Logged
		h.Data = c.Logged != 0 && !h.Freed
		if c.Listed {
			h.Newest = max(h.Newest, c.Kept, c.Whole+1)
		}
	}
	for i := range s.chunks {
		cs := &s.chunks[i]
		if !cs.live || cs.pool != pool || s.plant.heldMappedOnly {
			continue
		}
		for _, oi := range cs.pending {
			o := &s.ops[oi]
			if o.dropped || o.req.Recover {
				continue
			}
			h := chunk(cs.id)
			missed := h.Newest > h.Version
			h.Newest = max(h.Newest, o.version)
			switch {
			case o.torn || o.err != nil || !o.holdsVersion():
			case o.freesChunk():
				h.Version, h.Freed, h.Data = o.version, true, false
			default:
				h.Freed, h.Data = false, true
				if !missed {
					h.Version = o.version
				}
			}
		}
	}
	for i := range s.doubt {
		if e := &s.doubt[i].entry; e.Pool == pool {
			h := chunk(e.Chunk)
			h.Newest = max(h.Newest, e.Version)
		}
	}
	const finest = 1 << 31
	for i := range dst[from:] {
		if h := &dst[from+i]; s.ix.LostPG(pool, core.PGIndexOf(h.Chunk.Hash(), finest), finest) {
			h.Newest = math.MaxUint64
		}
	}
	return dst
}

// freesChunk reports an op that punches its whole chunk.
func (o *op) freesChunk() bool {
	return slices.ContainsFunc(o.items, func(it item) bool {
		return it.entry.Kind == disklog.EntryPunch && it.entry.First == 0 && it.entry.Count == core.BlocksPerChunk
	})
}
