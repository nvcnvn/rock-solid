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

// LostPool is the pool ID the index keeps, laid out as under DoubtPool, the chunks a replay found
// named after a lost record, which the store reports whole at no version until their PG decides.
const LostPool core.PoolID = DoubtPool - 1

const doubtKeySize = 4 + chunkKeySize

// KeepDoubt keeps version v of chunk c in doubt, unless the index keeps a newer one already.
func (x *Index) KeepDoubt(pool core.PoolID, c core.ChunkID, v uint64) { x.keep(DoubtPool, pool, c, v) }

// KeepLost keeps chunk c, named at version v after a lost record, unless the index keeps a newer one.
func (x *Index) KeepLost(pool core.PoolID, c core.ChunkID, v uint64) { x.keep(LostPool, pool, c, v) }

// Doubts appends the versions the index keeps in doubt, as chunk writes.
func (x *Index) Doubts(dst []disklog.Entry) []disklog.Entry { return x.kept(DoubtPool, dst) }

// Lost appends the chunks the index keeps as named after a lost record, as chunk writes.
func (x *Index) Lost(dst []disklog.Entry) []disklog.Entry { return x.kept(LostPool, dst) }

func (x *Index) keep(under, pool core.PoolID, c core.ChunkID, v uint64) {
	k := appendChunkPrefix(binary.BigEndian.AppendUint32(x.key[:0], uint32(under)), pool, c)
	x.key = k
	if old, ok := x.tree.Get(k); ok && binary.LittleEndian.Uint64(old) >= v {
		return
	}
	x.val = binary.LittleEndian.AppendUint64(x.val[:0], v)
	x.must(x.tree.Put(k, x.val))
}

func (x *Index) kept(under core.PoolID, dst []disklog.Entry) []disklog.Entry {
	x.lo = binary.BigEndian.AppendUint32(x.lo[:0], uint32(under))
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

// decideDoubt applies decision marker e, which also ends the doubt and lostness of its PG's chunks:
// the decision kept such a version and lists the chunk for it, or dropped it.
func (x *Index) decideDoubt(e *disklog.Entry) {
	x.decide(e)
	var gone [][]byte
	for _, under := range []core.PoolID{DoubtPool, LostPool} {
		x.lo = binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(x.lo[:0], uint32(under)), uint32(e.Pool))
		x.tree.Iter(&x.it)
		for ok := x.it.SeekGE(x.lo); ok && bytes.HasPrefix(x.it.Key(), x.lo); ok = x.it.Next() {
			if k := x.it.Key(); core.PGIndexOf(binary.BigEndian.Uint64(k[8:]), uint32(e.Length)) == e.Owner {
				gone = append(gone, bytes.Clone(k))
			}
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
