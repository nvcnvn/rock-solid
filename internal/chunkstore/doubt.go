package chunkstore

import (
	"bytes"
	"encoding/binary"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// DoubtPool is the pool ID the index keeps the versions a replay left in doubt under, one key per
// chunk after DoubtPool and the chunk's own key prefix, valued its newest version in doubt, until a
// decision of its PG is applied; no chunk may use it.
const DoubtPool core.PoolID = ResendPool - 1

// LostPool is the pool ID the index keeps a disk's lostness under: from a replay that passed a lost
// record, a key of LostPool alone valued the newest LSN that replay applied; a decision key of each
// PG that logged a decision past that LSN, with DecisionPool's layout and value; and, laid out as
// under DoubtPool, the chunks the replay found named after the lost record, which the store reports
// whole at no version until their PG decides. The key of a chunk the disk then lists stays until a refill replaces the copy: its value
// is followed by the interval of the give-up that left the chunk unfound over that doubt, if one did (giveUpLost).
const LostPool core.PoolID = DoubtPool - 1

const (
	doubtKeySize  = 4 + chunkKeySize
	lostValueSize = 8 + 4
)

// KeepDoubt keeps version v of chunk c in doubt, unless the index keeps a newer one already.
func (x *Index) KeepDoubt(pool core.PoolID, c core.ChunkID, v uint64) { x.keep(DoubtPool, pool, c, v) }

// KeepLost keeps chunk c, named at version v after a lost record, unless the index keeps a newer one.
func (x *Index) KeepLost(pool core.PoolID, c core.ChunkID, v uint64) {
	if old, at, ok := x.lostAt(pool, c); ok && at != 0 {
		v = max(v, old)
		x.must(x.tree.Delete(x.key))
	}
	x.keep(LostPool, pool, c, v)
}

// lostAt is the version the index keeps chunk c at as named after a lost record, and the interval of the give-up that left it unfound over that,
// 0 for none. It leaves the key in x.key.
func (x *Index) lostAt(pool core.PoolID, c core.ChunkID) (v uint64, givenUp uint32, ok bool) {
	x.key = appendChunkPrefix(binary.BigEndian.AppendUint32(x.key[:0], uint32(LostPool)), pool, c)
	val, ok := x.tree.Get(x.key)
	if !ok {
		return 0, 0, false
	}
	if len(val) == lostValueSize {
		givenUp = binary.LittleEndian.Uint32(val[8:])
	}
	return binary.LittleEndian.Uint64(val), givenUp, true
}

// pastLost reports whether an entry logged at LSN lsn came after the start that found the disk's lost record, so that what the index keeps of it
// was there when the entry was logged.
func (x *Index) pastLost(lsn uint64) bool {
	found, ok := x.markedAt(LostPool)
	return ok && lsn > found
}

// endLost ends what the index keeps of entry e's chunk as named after a lost record: e, logged at LSN lsn, ends a refill of the whole chunk.
func (x *Index) endLost(e *disklog.Entry, lsn uint64) {
	if _, _, ok := x.lostAt(e.Pool, e.Chunk); ok && x.pastLost(lsn) {
		x.must(x.tree.Delete(x.key))
	}
}

// giveUpLost reports whether give-up entry e, logged at LSN lsn, leaves its chunk unfound: the disk's copy may miss an acknowledged write that a
// lost record held, and no give-up said so yet. It notes the give-up's interval, so that e replayed again does the same, and one of a later interval
// takes the copy as it is.
func (x *Index) giveUpLost(e *disklog.Entry, lsn uint64) bool {
	v, at, ok := x.lostAt(e.Pool, e.Chunk)
	if !ok || !x.pastLost(lsn) {
		return false
	}
	if e.Version == 0 || at != 0 && at < e.Interval {
		x.must(x.tree.Delete(x.key))
		return false
	}
	x.val = binary.LittleEndian.AppendUint32(binary.LittleEndian.AppendUint64(x.val[:0], v), max(at, e.Interval))
	x.must(x.tree.Put(x.key, x.val))
	return true
}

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
		if len(k) != doubtKeySize {
			continue
		}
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
// the decision kept such a version and lists the chunk for it, or dropped it. What it lists of those named after a lost record stays kept so, as the
// copy is still the one that may miss a write, unless an operator gave the whole PG up before e and was told of such copies. One it lists as never served stays in doubt (Unserved). One logged before the
// start that found the disk lost, and replayed again since, knew of no lost record and ends no lostness.
// It may end the doubt of a torn tail: the mark that tail left on the disk brings it back when replay ends. A stood entry, which no PG's decision ended
// yet, it marks.
func (x *Index) decideDoubt(e *disklog.Entry, lsn uint64) {
	if e.Kind == disklog.EntryStood {
		x.markSince(StoodPool, lsn)
		return
	}
	x.decide(e, lsn)
	x.decidedSince(StoodPool, e, lsn)
	var gone [][]byte
	for _, under := range []core.PoolID{DoubtPool, LostPool} {
		if found, ok := x.markedAt(LostPool); under == LostPool && ok && lsn <= found {
			continue
		}
		x.lo = binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(x.lo[:0], uint32(under)), uint32(e.Pool))
		x.tree.Iter(&x.it)
		for ok := x.it.SeekGE(x.lo); ok && bytes.HasPrefix(x.it.Key(), x.lo); ok = x.it.Next() {
			if k := x.it.Key(); len(k) == doubtKeySize && core.PGIndexOf(binary.BigEndian.Uint64(k[8:]), uint32(e.Length)) == e.Owner {
				gone = append(gone, bytes.Clone(k))
			}
		}
	}
	for _, k := range gone {
		if core.PoolID(binary.BigEndian.Uint32(k)) == LostPool && !e.Last && (x.plant == nil || !x.plant.decisionEndsLost) {
			if ch, _ := x.Chunk(e.Pool, core.ChunkIDFromBytes([core.ChunkIDSize]byte(k[16:doubtKeySize]))); ch.ListedIn != 0 {
				continue
			}
		}
		x.must(x.tree.Delete(k))
	}
	for _, cv := range x.imaged {
		if ch, _ := x.Chunk(e.Pool, cv.Chunk); ch.ListedIn == e.Interval {
			x.KeepDoubt(e.Pool, cv.Chunk, cv.Version)
		}
	}
}

// Unserved reports whether chunk c, whose entry is ch, is listed for a version its decision left unfound and never served: the
// index keeps that version in doubt until the next decision, where a replay leaves none of an interval already decided.
func (x *Index) Unserved(pool core.PoolID, c core.ChunkID, ch Chunk) bool {
	x.key = appendChunkPrefix(binary.BigEndian.AppendUint32(x.key[:0], uint32(DoubtPool)), pool, c)
	v, ok := x.tree.Get(x.key)
	return ok && binary.LittleEndian.Uint64(v) == ch.Listed
}

// markedAt is the LSN markSince last kept under pool ID under, false if it kept none.
func (x *Index) markedAt(under core.PoolID) (uint64, bool) {
	x.lo = binary.BigEndian.AppendUint32(x.lo[:0], uint32(under))
	v, ok := x.tree.Get(x.lo)
	if !ok {
		return 0, false
	}
	return binary.LittleEndian.Uint64(v), true
}

// MarkLost keeps that a replay passed a lost record and applied records up to LSN lsn: every PG of
// the disk is lost until it logs a decision past lsn, whatever restarts come first.
func (x *Index) MarkLost(lsn uint64) { x.markSince(LostPool, lsn) }

// markSince keeps under pool ID under that each PG of the disk has decided nothing since LSN lsn.
func (x *Index) markSince(under core.PoolID, lsn uint64) {
	x.lo = binary.BigEndian.AppendUint32(x.lo[:0], uint32(under))
	var gone [][]byte
	x.tree.Iter(&x.it)
	for ok := x.it.SeekGE(x.lo); ok && bytes.HasPrefix(x.it.Key(), x.lo); ok = x.it.Next() {
		if len(x.it.Key()) == decisionSize {
			gone = append(gone, bytes.Clone(x.it.Key()))
		}
	}
	for _, k := range gone {
		x.must(x.tree.Delete(k))
	}
	x.val = binary.LittleEndian.AppendUint64(x.val[:0], lsn)
	x.must(x.tree.Put(x.lo, x.val))
}

// LostDecided keeps that decision marker e, logged at LSN lsn, ends its PG's lostness, if the disk
// is lost and lsn is past the replay that found it so.
func (x *Index) LostDecided(e *disklog.Entry, lsn uint64) { x.decidedSince(LostPool, e, lsn) }

// decidedSince keeps under pool ID under decision marker e, logged at LSN lsn, if that is past what markSince kept.
func (x *Index) decidedSince(under core.PoolID, e *disklog.Entry, lsn uint64) {
	if at, ok := x.markedAt(under); !ok || lsn <= at {
		return
	}
	x.val = binary.LittleEndian.AppendUint32(x.val[:0], e.Interval)
	x.must(x.tree.Put(x.pgKeyUnder(under, e.Pool, e.Owner, uint32(e.Length)), x.val))
}

// LostPG reports whether the disk is lost and has logged no decision since of PG pg of the pool's
// pgs PGs, or of the PG it split from.
func (x *Index) LostPG(pool core.PoolID, pg, pgs uint32) bool {
	return x.undecidedSince(LostPool, pool, pg, pgs)
}

// undecidedSince reports whether markSince kept a mark under pool ID under, and the disk has logged no decision since of PG
// pg of the pool's pgs PGs, or of the PG it split from.
func (x *Index) undecidedSince(under, pool core.PoolID, pg, pgs uint32) bool {
	if _, ok := x.markedAt(under); !ok {
		return false
	}
	for {
		if _, ok := x.tree.Get(x.pgKeyUnder(under, pool, pg, pgs)); ok {
			return false
		}
		if pgs <= 1 {
			return true
		}
		pg, pgs = pg/2, pgs/2
	}
}

func (x *Index) pgKeyUnder(under, pool core.PoolID, pg, pgs uint32) []byte {
	k := x.decisionKey(pool, pg, pgs)
	binary.BigEndian.PutUint32(k, uint32(under))
	return k
}

// lostOrDoubtKey reports whether k, v is a key and value the index keeps under DoubtPool, LostPool or StoodPool.
func lostOrDoubtKey(k, v []byte) bool {
	switch {
	case len(k) < 4:
		return false
	case core.PoolID(binary.BigEndian.Uint32(k)) == DoubtPool:
		return len(k) == doubtKeySize && len(v) == 8
	case core.PoolID(binary.BigEndian.Uint32(k)) == StoodPool && len(k) == doubtKeySize:
		return false
	case core.PoolID(binary.BigEndian.Uint32(k)) != LostPool && core.PoolID(binary.BigEndian.Uint32(k)) != StoodPool:
		return false
	case len(k) == decisionSize:
		return len(v) == 4 && k[8] <= 31 && binary.BigEndian.Uint32(k[9:]) < 1<<k[8]
	}
	return (len(k) == 4 || len(k) == doubtKeySize) && len(v) == 8 || len(k) == doubtKeySize && len(v) == lostValueSize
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

// takeDecisions applies each decision that replay dropped at the log's end or finds marked by an earlier start (disklog's Taken) and that went out
// before LSN lsn, where its record would have been replayed but for the damage. It comes at the LSN durable as it went out, as the log gives the
// record's own out again, and ends no lostness an earlier start found by then. One up to the replay point is in the index, as is any once a later segment's
// header names the first checkpoint of the start that took it.
// One found too late for its place (Passed) is lost: over what the disk logged since, as with lateTaken, it would drop writes made after it; left out
// without a word, as with lateSkipped, what it dropped would be back.
func (s *Store) takeDecisions(lsn uint64) error {
	for _, t := range s.rec.Taken(lsn) {
		switch {
		case s.plant.lateTaken && t.Durable >= s.replayLSN:
		case t.Durable <= s.replayLSN, s.plant.lateSkipped && t.Passed:
			continue
		case t.Passed:
			s.lost.passed = append(s.lost.passed, t)
			continue
		}
		if err := s.replay(&disklog.Event{Kind: disklog.Replayed, LSN: t.Durable, Entries: t.Entries, Payloads: make([]uint64, len(t.Entries))}); err != nil {
			return err
		}
	}
	return nil
}

// passedLost takes each chunk that a decision found too late lists, in its own record or in those before it (unmarked), for named after a lost record, at
// the newest version the disk logged of it: the disk may list it no more, or hold a write again that the decision dropped.
func (s *Store) passedLost() {
	if len(s.lost.passed) == 0 {
		return
	}
	es := slices.Clone(s.ix.unmarked)
	for _, t := range s.lost.passed {
		es = append(es, t.Entries...)
	}
	s.nameLost(es)
}

// outrankedLost takes each chunk that an outranked record names, or the list of a decision it may have ended (unmarked), for named after a lost record.
func (s *Store) outrankedLost() {
	var es []disklog.Entry
	for _, l := range s.rec.Outranked() {
		if s.indexNeeds(&l) {
			es = append(es, l.Entries...)
		}
	}
	if len(es) > 0 {
		s.nameLost(append(es, s.ix.unmarked...))
	}
}

// nameLost takes each chunk es names for named after a lost record, whatever the versions the disk holds of it tell.
func (s *Store) nameLost(es []disklog.Entry) {
	for _, e := range es {
		if e.Kind == disklog.EntryDecision || e.Kind == disklog.EntryBlob {
			continue
		}
		e.Kind = disklog.EntryMissing
		ch, _ := s.ix.Chunk(e.Pool, e.Chunk)
		e.Version = max(e.Version, ch.Version)
		for _, i := range s.heldOf(PoolChunk{e.Pool, e.Chunk}) {
			e.Version = max(e.Version, s.held[i].entry.Version)
		}
		s.lost.after = append(s.lost.after, e)
	}
}
