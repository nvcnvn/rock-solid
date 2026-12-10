package chunkstore

import (
	"bytes"
	"encoding/binary"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// DoubtPool is the pool ID the index keeps the versions a replay left in doubt under, one key per
// chunk after DoubtPool and the chunk's own key prefix, valued its newest version in doubt, until a
// decision of its PG is applied; no chunk may use it.
const DoubtPool core.PoolID = ResendPool - 1

const doubtKeySize = 4 + chunkKeySize

func (x *Index) doubtKey(pool core.PoolID, c core.ChunkID) []byte {
	x.key = appendChunkPrefix(binary.BigEndian.AppendUint32(x.key[:0], uint32(DoubtPool)), pool, c)
	return x.key
}

// KeepDoubt keeps version v of chunk c in doubt, unless the index keeps a newer one already.
func (x *Index) KeepDoubt(pool core.PoolID, c core.ChunkID, v uint64) {
	k := x.doubtKey(pool, c)
	if old, ok := x.tree.Get(k); ok && binary.LittleEndian.Uint64(old) >= v {
		return
	}
	x.val = binary.LittleEndian.AppendUint64(x.val[:0], v)
	x.must(x.tree.Put(k, x.val))
}

// Doubts appends the versions the index keeps in doubt, as chunk writes.
func (x *Index) Doubts(dst []disklog.Entry) []disklog.Entry {
	x.lo = binary.BigEndian.AppendUint32(x.lo[:0], uint32(DoubtPool))
	x.tree.Iter(&x.it)
	for ok := x.it.SeekGE(x.lo); ok && bytes.HasPrefix(x.it.Key(), x.lo); ok = x.it.Next() {
		k := x.it.Key()
		dst = append(dst, disklog.Entry{
			Kind:    disklog.EntryWrite,
			Pool:    core.PoolID(binary.BigEndian.Uint32(k[4:])),
			Chunk:   core.ChunkIDFromBytes([core.ChunkIDSize]byte(k[16:doubtKeySize])),
			Version: binary.LittleEndian.Uint64(x.it.Value()),
		})
	}
	return dst
}

// decideDoubt applies decision marker e, which also ends the doubt of its PG's chunks: the
// decision kept such a version and lists the chunk for it, or dropped it.
func (x *Index) decideDoubt(e *disklog.Entry) {
	x.decide(e)
	x.lo = binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(x.lo[:0], uint32(DoubtPool)), uint32(e.Pool))
	var gone [][]byte
	x.tree.Iter(&x.it)
	for ok := x.it.SeekGE(x.lo); ok && bytes.HasPrefix(x.it.Key(), x.lo); ok = x.it.Next() {
		if k := x.it.Key(); core.PGIndexOf(binary.BigEndian.Uint64(k[8:]), uint32(e.Length)) == e.Owner {
			gone = append(gone, bytes.Clone(k))
		}
	}
	for _, k := range gone {
		x.must(x.tree.Delete(k))
	}
}

// keepDoubt is the versions in doubt the store opens with: those replay dropped or found marked
// and those the index kept, as doubted filters them, each kept in the index. A version in doubt
// lasts until its PG's next decision whatever restarts come first: the disk keeps a dropped
// record's header marked in doubt until a checkpoint taken since the store opened, which holds
// these keys, lets its segment be reused.
func (s *Store) keepDoubt(es []disklog.Entry) []item {
	d := s.doubted(s.ix.Doubts(es))
	for i := range d {
		e := &d[i].entry
		s.ix.KeepDoubt(e.Pool, e.Chunk, e.Version)
	}
	return d
}
