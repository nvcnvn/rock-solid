package chunkstore

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"math/bits"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// The resend table's keys are ResendPool u32 | pool u32 | log₂ of the pool's PG count u8 | PG u32 |
// session u64 | incarnation u64, all big-endian: that key holds the session's watermark in the PG,
// and with a request ID appended, the chunk and version the request's write took. A PG's table is
// one key range per PG count it had, since entries and watermarks logged before a split hold for
// both halves.
const (
	resendWatermarkSize = 4 + 4 + 1 + 4 + 8 + 8
	resendKeySize       = resendWatermarkSize + 8
	resendValueSize     = core.ChunkIDSize + 8
	// ResendPool is the pool ID the index keeps the resend table under; no chunk may use it.
	ResendPool core.PoolID = DecisionPool - 1
)

func (x *Index) resendPrefix(dst []byte, pool core.PoolID, level uint8, pg uint32) []byte {
	dst = binary.BigEndian.AppendUint32(dst, uint32(ResendPool))
	dst = binary.BigEndian.AppendUint32(dst, uint32(pool))
	return binary.BigEndian.AppendUint32(append(dst, level), pg)
}

func (x *Index) watermarkKey(pool core.PoolID, level uint8, pg uint32, session, inc uint64) []byte {
	x.key = x.resendPrefix(x.key[:0], pool, level, pg)
	return binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint64(x.key, session), inc)
}

// lowestLevel is the smallest log₂ PG count of the pool's resend table, which a walk over a PG's
// ancestors stops at, or false when the pool has none.
func (x *Index) lowestLevel(pool core.PoolID) (uint8, bool) {
	x.lo = binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(x.lo[:0], uint32(ResendPool)), uint32(pool))
	x.tree.Iter(&x.it)
	if !x.it.SeekGE(x.lo) {
		return 0, false
	}
	k := x.it.Key()
	if len(k) < resendWatermarkSize || core.PoolID(binary.BigEndian.Uint32(k)) != ResendPool || core.PoolID(binary.BigEndian.Uint32(k[4:])) != pool {
		return 0, false
	}
	return k[8], true
}

// ancestors calls f with chunk c's PG of the pool's pgs PGs and then each PG it split from, down to
// the lowest PG count the pool's table holds, until f returns false.
func (x *Index) ancestors(pool core.PoolID, c core.ChunkID, pgs uint32, f func(level uint8, pg uint32) bool) {
	lowest, ok := x.lowestLevel(pool)
	if !ok {
		return
	}
	top := uint8(bits.TrailingZeros32(pgs))
	pg := core.PGIndexOf(c.Hash(), pgs)
	for l := int(top); l >= int(lowest); l-- {
		if !f(uint8(l), pg>>(top-uint8(l))) {
			return
		}
	}
}

// watermark is the session's watermark in chunk c's PG and its ancestors, 0 for none.
func (x *Index) watermark(pool core.PoolID, c core.ChunkID, pgs uint32, session, inc uint64) uint64 {
	var wm uint64
	x.ancestors(pool, c, pgs, func(level uint8, pg uint32) bool {
		if v, ok := x.tree.Get(x.watermarkKey(pool, level, pg, session, inc)); ok {
			wm = max(wm, binary.LittleEndian.Uint64(v))
		}
		return true
	})
	return wm
}

// Resent looks a client write up in the resend table of chunk c's PG of the pool's pgs PGs: the
// version of c the request took, 0 for none, and whether the request is at or below its session's
// watermark, so its client already heard an earlier attempt's answer.
func (x *Index) Resent(pool core.PoolID, c core.ChunkID, pgs uint32, session, inc, request uint64) (version uint64, stale bool) {
	if request <= x.watermark(pool, c, pgs, session, inc) {
		return 0, true
	}
	x.ancestors(pool, c, pgs, func(level uint8, pg uint32) bool {
		k := binary.BigEndian.AppendUint64(x.watermarkKey(pool, level, pg, session, inc), request)
		if v, ok := x.tree.Get(k); ok && len(v) == resendValueSize && core.ChunkIDFromBytes([core.ChunkIDSize]byte(v)) == c {
			version = binary.LittleEndian.Uint64(v[core.ChunkIDSize:])
			return false
		}
		return true
	})
	return version, false
}

// waitWhole applies writer entry e once its version's last entry is applied, so the table never
// names a version the disk holds in part or not at all; a writer entry marked last has none after it.
func (x *Index) waitWhole(e *disklog.Entry) {
	if e.Last {
		x.writer(e)
		return
	}
	x.writers = slices.DeleteFunc(x.writers, func(w disklog.Entry) bool { return w.Pool == e.Pool && w.Chunk == e.Chunk })
	x.writers = append(x.writers, *e)
}

// versionEntry applies the writer entry waiting on write, slot or punch entry e's version if e is
// its last, and forgets one of another version of e's chunk, which a crash or a failure left in part.
func (x *Index) versionEntry(e *disklog.Entry) {
	i := slices.IndexFunc(x.writers, func(w disklog.Entry) bool { return w.Pool == e.Pool && w.Chunk == e.Chunk })
	if i < 0 || x.writers[i].Version == e.Version && !e.Last {
		return
	}
	w := x.writers[i]
	x.writers = slices.Delete(x.writers, i, i+1)
	if w.Version == e.Version {
		x.writer(&w)
	}
}

// writer applies a writer entry: the table names the request's version unless the request is at
// or below its session's watermark, and the entry trims its session.
func (x *Index) writer(e *disklog.Entry) {
	pgs := uint32(e.Length)
	top := uint8(bits.TrailingZeros32(pgs))
	pg := core.PGIndexOf(e.Chunk.Hash(), pgs)
	if e.Session >= purgerSessions {
		x.forgetOlderTerms(e)
	}
	wm := x.watermark(e.Pool, e.Chunk, pgs, e.Session, e.Incarnation)
	if e.Request > wm {
		k := binary.BigEndian.AppendUint64(x.watermarkKey(e.Pool, top, pg, e.Session, e.Incarnation), e.Request)
		x.val = binary.LittleEndian.AppendUint64(e.Chunk.AppendTo(x.val[:0]), e.Version)
		x.must(x.tree.Put(k, x.val))
	}
	x.trim(e, wm)
}

// forgetOlderTerms removes purger entry e's session's watermarks of older incarnations, its shard's older terms, in e's PG and its
// ancestors, and their entries of e's PG from intervals before e's: their punches are fenced or never resent, and no session table fences a
// purger's session, which would forget them. An entry of e's interval, or of a PG that split from the same one, may be of a punch nobody was answered for (holdsEnded).
func (x *Index) forgetOlderTerms(e *disklog.Entry) {
	pgs := uint32(e.Length)
	own := core.PGIndexOf(e.Chunk.Hash(), pgs)
	var gone [][]byte
	x.ancestors(e.Pool, e.Chunk, pgs, func(level uint8, pg uint32) bool {
		x.lo = append(x.lo[:0], x.watermarkKey(e.Pool, level, pg, e.Session, 0)...)
		x.hi = append(x.hi[:0], x.watermarkKey(e.Pool, level, pg, e.Session, e.Incarnation)...)
		x.tree.Iter(&x.it)
		for ok := x.it.SeekGE(x.lo); ok && bytes.Compare(x.it.Key(), x.hi) < 0; ok = x.it.Next() {
			if v := x.it.Value(); len(v) == resendValueSize && !(x.plant != nil && x.plant.termForgetsDoubt) {
				c, ver := core.ChunkIDFromBytes([core.ChunkIDSize]byte(v)), binary.LittleEndian.Uint64(v[core.ChunkIDSize:])
				if core.PGIndexOf(c.Hash(), pgs) != own || intervalOf(ver) >= intervalOf(e.Version) {
					continue
				}
			}
			gone = append(gone, bytes.Clone(x.it.Key()))
		}
		return true
	})
	for _, k := range gone {
		x.must(x.tree.Delete(k))
	}
}

// trim removes writer entry e's session's entries in its PG and its ancestors below its oldest
// outstanding request, the watermark at each, wm before, rising to the one before it. The oldest
// ID is counted over the PG as its pool was made, so an ancestor's watermark holds for the PG's split
// sibling too, and the client heard every request of theirs below it, so the trim holds whatever becomes of e's version.
func (x *Index) trim(e *disklog.Entry, wm uint64) {
	pgs := uint32(e.Length)
	oldest := e.Oldest
	if x.plant != nil && x.plant.trimOnAnswer {
		oldest = max(oldest, e.Request+1)
	}
	if oldest <= wm+1 {
		return
	}
	x.trims = append(x.trims, *e)
	x.trims[len(x.trims)-1].Oldest = oldest
	noWatermark := x.plant != nil && x.plant.noWatermark
	x.val = binary.LittleEndian.AppendUint64(x.val[:0], oldest-1)
	// Put first so that the walk reaches e's PG count in a table holding none of it.
	x.must(x.tree.Put(x.watermarkKey(e.Pool, uint8(bits.TrailingZeros32(pgs)), core.PGIndexOf(e.Chunk.Hash(), pgs), e.Session, e.Incarnation), x.val))
	x.ancestors(e.Pool, e.Chunk, pgs, func(level uint8, pg uint32) bool {
		x.lo = append(x.lo[:0], x.watermarkKey(e.Pool, level, pg, e.Session, e.Incarnation)...)
		x.hi = binary.BigEndian.AppendUint64(append(x.hi[:0], x.lo...), oldest)
		x.must(x.tree.DeleteRange(x.lo, x.hi))
		if !noWatermark {
			x.must(x.tree.Put(x.lo, x.val))
		}
		return true
	})
}

// forget removes chunk c's entries of versions above above from intervals before before, at
// every PG count of the pool's table, where its disk stops holding those versions: a give-up
// drops them all, and so does a recovery those from before its own. ponytail: scans the PG's whole table at each PG count, which only these
// rare steps pay; index entries by chunk too if a PG's outstanding writes grow large.
func (x *Index) forget(pool core.PoolID, c core.ChunkID, above uint64, before uint32) {
	lowest, ok := x.lowestLevel(pool)
	if !ok || x.plant != nil && x.plant.writerAtLog {
		return
	}
	x.dead = x.dead[:0]
	for l := uint(lowest); l < 32; l++ {
		x.lo = x.resendPrefix(x.lo[:0], pool, uint8(l), core.PGIndexOf(c.Hash(), 1<<l))
		x.tree.Iter(&x.it)
		for ok := x.it.SeekGE(x.lo); ok && bytes.HasPrefix(x.it.Key(), x.lo); ok = x.it.Next() {
			k, v := x.it.Key(), x.it.Value()
			if len(k) != resendKeySize || len(v) != resendValueSize || core.ChunkIDFromBytes([core.ChunkIDSize]byte(v)) != c {
				continue
			}
			if ver := binary.LittleEndian.Uint64(v[core.ChunkIDSize:]); ver > above && intervalOf(ver) < before {
				x.dead = append(x.dead, k...)
			}
		}
	}
	for k := range slices.Chunk(x.dead, resendKeySize) {
		x.must(x.tree.Delete(k))
	}
}

// forgetSettled is forget for every chunk of x.settled, those decision marker e lists or keeps an image of, from intervals before e's: a chunk's
// entries of versions above the one it keeps, which covers a recovery's rewrite, since only a listed chunk is recovered. It reads the PG's table once, however long the list.
func (x *Index) forgetSettled(e *disklog.Entry) {
	lowest, ok := x.lowestLevel(e.Pool)
	if !ok || len(x.settled) == 0 || x.plant != nil && x.plant.writerAtLog {
		return
	}
	slices.SortFunc(x.settled, func(a, b ChunkVersion) int {
		return cmp.Or(compareChunk(a.Chunk, b.Chunk), cmp.Compare(a.Version, b.Version))
	})
	x.dead = x.dead[:0]
	top := bits.TrailingZeros32(uint32(e.Length))
	for l := int(lowest); l < 32; l++ {
		// The PG's range at a PG count is the PG it split from, itself, or the PGs it splits into.
		first, last := e.Owner>>max(top-l, 0), e.Owner>>max(top-l, 0)
		if l > top {
			first, last = e.Owner<<(l-top), (e.Owner+1)<<(l-top)-1
		}
		x.lo = x.resendPrefix(x.lo[:0], e.Pool, uint8(l), first)
		x.hi = x.resendPrefix(x.hi[:0], e.Pool, uint8(l), last)
		x.tree.Iter(&x.it)
		for ok := x.it.SeekGE(x.lo); ok && len(x.it.Key()) >= len(x.hi) && bytes.Compare(x.it.Key()[:len(x.hi)], x.hi) <= 0; ok = x.it.Next() {
			k, v := x.it.Key(), x.it.Value()
			if len(k) != resendKeySize || len(v) != resendValueSize {
				continue
			}
			c, ver := core.ChunkIDFromBytes([core.ChunkIDSize]byte(v)), binary.LittleEndian.Uint64(v[core.ChunkIDSize:])
			i, named := slices.BinarySearchFunc(x.settled, c, func(s ChunkVersion, c core.ChunkID) int { return compareChunk(s.Chunk, c) })
			if named && ver > x.settled[i].Version && intervalOf(ver) < e.Interval {
				x.dead = append(x.dead, k...)
			}
		}
	}
	for k := range slices.Chunk(x.dead, resendKeySize) {
		x.must(x.tree.Delete(k))
	}
}

// forgetSessions removes the entries and watermarks of every session t fenced, with one range
// removal per PG count, PG and session: its writes are refused before any lookup, so they only
// take room.
func (x *Index) forgetSessions(t *SessionTable) {
	const sessionEnd = resendWatermarkSize - 8
	var dead [][]byte
	x.lo = binary.BigEndian.AppendUint32(x.lo[:0], uint32(ResendPool))
	x.tree.Iter(&x.it)
	for ok := x.it.SeekGE(x.lo); ok && bytes.HasPrefix(x.it.Key(), x.lo[:4]); {
		k := x.it.Key()
		if len(k) < sessionEnd {
			ok = x.it.Next()
			continue
		}
		hi := append(bytes.Clone(k[:sessionEnd]), bytes.Repeat([]byte{0xff}, resendKeySize-sessionEnd+1)...)
		if t.Fenced(binary.BigEndian.Uint64(k[sessionEnd-8:])) {
			dead = append(dead, bytes.Clone(k[:sessionEnd]), hi)
		}
		ok = x.it.SeekGE(hi)
	}
	for i := 0; i < len(dead); i += 2 {
		x.must(x.tree.DeleteRange(dead[i], dead[i+1]))
	}
}

// resendRecordSize is a resend record's size in a recovery buffer: session, incarnation, request
// (0 for a watermark), version (the watermark for one) and chunk.
const resendRecordSize = 4*8 + core.ChunkIDSize

// appendResendRecords appends the records a recovery read of chunk c carries: the session
// watermarks of c's PG and its ancestors, and c's entries there, each version's an older
// interval's that the disk holds, since removals keep the table to those.
func (x *Index) appendResendRecords(dst []byte, pool core.PoolID, c core.ChunkID, live []Extent) []byte {
	lowest, ok := x.lowestLevel(pool)
	if !ok || x.plant != nil && x.plant.recoveryForgetsIds {
		return dst
	}
	for l := uint(lowest); l < 32; l++ {
		x.lo = x.resendPrefix(x.lo[:0], pool, uint8(l), core.PGIndexOf(c.Hash(), 1<<l))
		x.tree.Iter(&x.it)
		for ok := x.it.SeekGE(x.lo); ok && bytes.HasPrefix(x.it.Key(), x.lo); ok = x.it.Next() {
			k, v := x.it.Key(), x.it.Value()
			session, inc := binary.BigEndian.Uint64(k[len(x.lo):]), binary.BigEndian.Uint64(k[len(x.lo)+8:])
			switch {
			case len(k) == resendWatermarkSize && len(v) == 8:
				dst = appendResendRecord(dst, session, inc, 0, binary.LittleEndian.Uint64(v), c)
			case len(k) == resendKeySize && len(v) == resendValueSize:
				ch, ver := core.ChunkIDFromBytes([core.ChunkIDSize]byte(v)), binary.LittleEndian.Uint64(v[core.ChunkIDSize:])
				if ch != c {
					continue
				}
				if x.plant != nil && x.plant.recoveryLiveOnly && !slices.ContainsFunc(live, func(e Extent) bool { return e.Version == ver }) {
					continue
				}
				dst = appendResendRecord(dst, session, inc, binary.BigEndian.Uint64(k[resendWatermarkSize:]), ver, ch)
			}
		}
	}
	return dst
}

func appendResendRecord(dst []byte, session, inc, request, version uint64, c core.ChunkID) []byte {
	for _, v := range [4]uint64{session, inc, request, version} {
		dst = binary.LittleEndian.AppendUint64(dst, v)
	}
	return c.AppendTo(dst)
}

// copied applies the resend entries recovery write e logged, once e is applied: the target first
// drops its own entries of e's chunk from older intervals, which the write leaves only as the
// source's entries name them, then takes the source's watermarks and, above them, its entries.
// Entries of a recovery write that tore are dropped with the chunk's next recovery.
func (x *Index) copied(e *disklog.Entry) {
	x.forget(e.Pool, e.Chunk, 0, e.Interval)
	for _, watermarks := range [2]bool{true, false} {
		for i := range x.copies {
			r := &x.copies[i]
			if r.Pool != e.Pool || r.Chunk != e.Chunk || r.Oldest != e.Version || (r.Request == 0) != watermarks {
				continue
			}
			pgs := uint32(r.Length)
			top := uint8(bits.TrailingZeros32(pgs))
			pg := core.PGIndexOf(r.Chunk.Hash(), pgs)
			wm := x.watermark(r.Pool, r.Chunk, pgs, r.Session, r.Incarnation)
			switch {
			case watermarks && r.Version > wm:
				x.val = binary.LittleEndian.AppendUint64(x.val[:0], r.Version)
				x.must(x.tree.Put(x.watermarkKey(r.Pool, top, pg, r.Session, r.Incarnation), x.val))
			case !watermarks && r.Request > wm:
				k := binary.BigEndian.AppendUint64(x.watermarkKey(r.Pool, top, pg, r.Session, r.Incarnation), r.Request)
				x.val = binary.LittleEndian.AppendUint64(r.Chunk.AppendTo(x.val[:0]), r.Version)
				x.must(x.tree.Put(k, x.val))
			}
		}
	}
	x.dropCopies(e.Pool, e.Chunk)
}

// dropCopies forgets the resend entries of chunk c's recovery writes not yet applied.
func (x *Index) dropCopies(pool core.PoolID, c core.ChunkID) {
	x.copies = slices.DeleteFunc(x.copies, func(r disklog.Entry) bool { return r.Pool == pool && r.Chunk == c })
}

// Reserved reports whether pool is one the index keeps its own entries under, which no chunk may use.
func Reserved(pool core.PoolID) bool {
	return pool == RecordPool || pool == DecisionPool || pool == ResendPool || pool == DoubtPool || pool == LostPool || pool == StoodPool
}
