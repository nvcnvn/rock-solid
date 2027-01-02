package chunkstore

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"math"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/lsm"
)

// PeerState appends to dst what a member reports to peering of PG pg of pool's pgs PGs: each
// chunk of the PG it logged or lists, and the newest interval whose decision it persisted for the
// PG, 0 for none. A primary's gated writes and punches that wait for peering's decision, and a
// member's write behind versions its replay gated, count as logged, and as held whole up to the
// first whose records failed; its own recovery copy counts once it maps. Until every write and
// punch of the PG's chunks has its records durable or failed, and every missing list being
// persisted is resolved, it returns ErrUnresolved, since what it reports would change after.
func (s *Store) PeerState(pool core.PoolID, pg, pgs uint32, dst []ChunkPeer) ([]ChunkPeer, uint32, error) {
	dst, decided, _, err := s.PeerPage(pool, pg, pgs, nil, math.MaxInt, dst)
	return dst, decided, err
}

// PeerPage is PeerState for at most limit of the PG's chunks in the index's key order, those behind after unless it is nil; more says others follow.
func (s *Store) PeerPage(pool core.PoolID, pg, pgs uint32, after *core.ChunkID, limit int, dst []ChunkPeer) (_ []ChunkPeer, decided uint32, more bool, _ error) {
	if err := s.unavailable(); err != nil {
		return dst, 0, false, err
	}
	if core.CheckPGCount(pgs) != nil || pg >= pgs || Reserved(pool) {
		return dst, 0, false, ErrRange
	}
	gated := false
	for i := range s.chunks {
		cs := &s.chunks[i]
		if !cs.live || cs.pool != pool || core.PGIndexOf(cs.id.Hash(), pgs) != pg {
			continue
		}
		if len(cs.waiting) > 0 || slices.ContainsFunc(cs.pending, func(oi int32) bool { return s.ops[oi].left > 0 }) {
			return dst, 0, false, ErrUnresolved
		}
		gated = gated || len(cs.pending) > 0
	}
	if len(s.persists) > 0 {
		return dst, 0, false, ErrUnresolved
	}
	n := len(dst)
	dst, more = s.ix.pgChunks(dst, pool, pg, pgs, after, limit)
	var end *core.ChunkID
	if more {
		end = &core.ChunkID{}
		*end = dst[len(dst)-1].Chunk
	}
	on := func(c core.ChunkID) bool {
		return (after == nil || compareKeys(c, *after) > 0) && (end == nil || compareKeys(c, *end) <= 0)
	}
	for i := range s.chunks {
		if cs := &s.chunks[i]; gated && cs.live && cs.pool == pool && len(cs.pending) > 0 && core.PGIndexOf(cs.id.Hash(), pgs) == pg && on(cs.id) {
			dst = s.peerGated(dst, n, cs)
		}
	}
	dst = s.peerDoubt(dst, n, pool, pg, pgs, on)
	slices.SortFunc(dst[n:], func(a, b ChunkPeer) int { return compareKeys(a.Chunk, b.Chunk) })
	if len(dst)-n > limit {
		dst, more = dst[:n+limit], true
	}
	return dst, s.Decided(pool, pg, pgs), more, nil
}

// compareKeys orders chunks as the index's keys do.
func compareKeys(a, b core.ChunkID) int {
	var x, y [core.ChunkIDSize]byte
	return cmp.Or(cmp.Compare(a.Hash(), b.Hash()), bytes.Compare(a.AppendTo(x[:0]), b.AppendTo(y[:0])))
}

// peerGated folds chunk cs's gated writes and punches into its report among dst[from:], adding
// one for a chunk the index does not hold.
func (s *Store) peerGated(dst []ChunkPeer, from int, cs *chunkState) []ChunkPeer {
	j := slices.IndexFunc(dst[from:], func(c ChunkPeer) bool { return c.Chunk == cs.id })
	if j < 0 {
		dst = append(dst, ChunkPeer{Chunk: cs.id})
		j = len(dst) - 1
	} else {
		j += from
	}
	c := &dst[j]
	c.Whole, c.Logged = s.gatedHeld(cs, c.Whole, c.Logged)
	c.Empty = false
	return dst
}

// emptyWalk is the most punched runs of a chunk emptyAfter reads: each chunk of a peering reply costs the disk's loop that.
const emptyWalk = 16

// emptyAfter reports whether the live map of the chunk with key prefix, whose entry it stands on, holds no
// block: none was written, or every one was punched since. One of more than emptyWalk punched runs is taken to
// hold some. It leaves it past the entry.
func emptyAfter(it *lsm.Iter, prefix []byte) bool {
	n := 0
	for ok := it.Next(); ok && len(it.Key()) >= frozenKeySize && bytes.HasPrefix(it.Key(), prefix) && binary.BigEndian.Uint64(it.Key()[chunkKeySize:]) == 0; ok = it.Next() {
		if e, ok := decodeExtent(it.Key(), it.Value()); ok && e.LBA != 0 || n == emptyWalk {
			return false
		}
		n++
	}
	return true
}

// gatedHeld folds chunk cs's gated writes and punches into whole and logged, the newest version the disk holds whole
// and the newest it logged any of: whole up to the first whose records failed or a crash tore.
func (s *Store) gatedHeld(cs *chunkState, whole, logged uint64) (uint64, uint64) {
	all := true
	for _, oi := range cs.pending {
		o := &s.ops[oi]
		if o.dropped {
			continue
		}
		all = all && o.err == nil && !o.torn
		if o.req.Recover {
			// A primary's own recovery copy changes nothing it reports until it maps: the chunk stays listed until then.
			continue
		}
		if all {
			whole = max(whole, o.version)
		}
		if o.holdsVersion() {
			logged = max(logged, o.version)
		}
	}
	return whole, logged
}

// Images appends to dst, for each chunk of peer, a PG's report from PeerState, that the store lists nothing of, the
// versions its copy is an image of: a decision keeping one leaves the disk holding it clean once it settles away the
// gated versions above it, which this process never mapped. They are the newest version its index maps whole and each
// gated one it holds whole above it, but none below its last recovery's version: a decision that keeps an older version
// drops that one with the blocks recovery copied under it, which the older image lacks. Nor is one below an ungated write
// it holds, which settling leaves to map, nor below a marked one, which replay maps. A chunk the store holds whole at no
// version, logged after a lost record, has none.
func (s *Store) Images(pool core.PoolID, pg, pgs uint32, peer []ChunkPeer, dst []ChunkVersion) []ChunkVersion {
	lost := s.LostPG(pool, pg, pgs)
	for i := range peer {
		c := peer[i].Chunk
		if peer[i].Listed || lost && slices.ContainsFunc(s.lost.after, func(e disklog.Entry) bool { return e.Pool == pool && e.Chunk == c }) {
			continue
		}
		dst = s.images(pool, c, dst)
	}
	return dst
}

func (s *Store) images(pool core.PoolID, c core.ChunkID, dst []ChunkVersion) []ChunkVersion {
	start := len(dst)
	ch, _ := s.ix.Chunk(pool, c)
	if ch.Whole >= ch.Recovered {
		dst = append(dst, ChunkVersion{Chunk: c, Version: ch.Whole})
	}
	ci, ok := s.chunkOf[PoolChunk{pool, c}]
	if !ok {
		return dst
	}
	marked := s.markedBelow(pool, c)
	for _, oi := range s.chunks[ci].pending {
		o := &s.ops[oi]
		switch {
		case o.dropped || o.req.Recover:
		case o.err != nil || o.torn:
			return dst
		case o.version <= ch.Whole:
		default:
			if !o.req.Gated || intervalOf(o.version) < marked && !s.plant.imageOverMarker {
				dst = dst[:start]
			}
			if o.version >= ch.Recovered {
				dst = append(dst, ChunkVersion{Chunk: c, Version: o.version})
			}
		}
	}
	return dst
}

// LoggedAbove reports whether the disk logged any of a version of chunk c of pool above the one its index maps, gated,
// folded in as peering reports it: its mapped image is then not the newest it holds.
func (s *Store) LoggedAbove(pool core.PoolID, c core.ChunkID) bool {
	ci, ok := s.chunkOf[PoolChunk{pool, c}]
	if !ok {
		return false
	}
	ch, _ := s.ix.Chunk(pool, c)
	_, logged := s.gatedHeld(&s.chunks[ci], 0, ch.Version)
	return logged > ch.Version
}

// Settled is the version a member settles chunk c of pool at once it persisted a decision: its newest ordered if the
// decision lists the chunk, whose persist dropped every version above the listed one, else its newest whole, as it
// reported it to peering, so that it drops the part of a later version a crash or a failed write left.
func (s *Store) Settled(pool core.PoolID, c core.ChunkID) uint64 {
	if ch, _ := s.ix.Chunk(pool, c); ch.ListedIn != 0 && !s.plant.settleTorn {
		return s.Newest(pool, c)
	}
	return s.newestWhole(pool, c)
}

// newestWhole is the newest version of chunk c of pool the store holds whole, with every one below it, as it reports it
// to peering. With settleTorn it is the newest ordered.
func (s *Store) newestWhole(pool core.PoolID, c core.ChunkID) uint64 {
	ch, _ := s.ix.Chunk(pool, c)
	ci, ok := s.chunkOf[PoolChunk{pool, c}]
	if !ok || s.plant.settleTorn {
		return s.Newest(pool, c)
	}
	whole, _ := s.gatedHeld(&s.chunks[ci], ch.Whole, 0)
	return whole
}

// wholeHeld is the newest version of a chunk's held items run, in log order, that the run holds whole, with every one
// before it: a crash tore the version after. With settleTorn it is the newest of any.
func wholeHeld(run []item, settleTorn bool) uint64 {
	var keep uint64
	whole := true
	for k := 0; k < len(run); {
		v, last := run[k].entry.Version, false
		for ; k < len(run) && run[k].entry.Version == v; k++ {
			last = last || run[k].entry.Last
		}
		if whole = whole && (last || settleTorn); whole {
			keep = max(keep, v)
		}
	}
	return keep
}

// gateFailed keeps the records of failed ungated op o gated and torn, as replay keeps a crash's, for the next decision
// to settle, when some are durable and replay would hold them, and answers its client: mapped, they would leave the
// disk holding no version whole while it reports the one below as whole.
func (s *Store) gateFailed(o *op, out *Output) {
	if o.req.Gated || o.req.Recover || s.rec != nil || !o.holdsVersion() || !s.gates(&o.items[len(o.items)-1].entry) {
		return
	}
	out.Replies = append(out.Replies, Reply{ID: o.req.ID, Version: o.version, Err: o.err})
	o.req.Gated, o.torn, o.answered, o.err = true, true, true, nil
	for j := range o.items {
		if it := &o.items[j]; it.state == itemDurable {
			s.unmappedLive(it, -1)
			// A slot write is its op's last item, so only a failed log leaves one durable in a failed op.
			s.pinSlot(it)
		}
	}
}

// gates reports whether replay holds entry e back: a write, punch or writer of an interval at or past the
// newest decision the disk persisted for a PG holding its chunk, at any PG count.
func (s *Store) gates(e *disklog.Entry) bool {
	return heldKind(e.Kind) && !s.plant.mapOnReplay && !s.marked(e.Pool, e.Chunk, e.Version)
}

// marked reports whether version v of chunk c is of an interval before the newest decision the disk persisted for the
// chunk's PG, or it persisted none: replay maps v by that decision's marker, and no later image entry takes it back. One
// still gated is a primary's that persisted the decision keeping v and never activated its interval.
func (s *Store) marked(pool core.PoolID, c core.ChunkID, v uint64) bool {
	return intervalOf(v) < s.markedBelow(pool, c)
}

// markedBelow is the interval below which every version of chunk c is marked. It takes 32 index lookups, so a caller with
// many versions of a chunk asks once.
func (s *Store) markedBelow(pool core.PoolID, c core.ChunkID) uint32 {
	// ponytail: up to 32 index lookups per replayed entry; cache per PG if replay time matters.
	const finest = 1 << 31
	if d := s.ix.Decided(pool, core.PGIndexOf(c.Hash(), finest), finest); d != 0 {
		return d
	}
	return math.MaxUint32
}

// Settle is peering's decision on chunk c of pool's gated writes and punches not mapped yet, given as the version keep it kept: those on keep's chain, at keep or below it in keep's interval, and every one before such a one, are mapped in version order, and the others dropped, never mapped, even if committed, the chunk's version and snapshot epoch given back to what the first dropped one found. One ordered in an earlier interval than keep's with none of keep's interval after it is dropped even if keep is above it by number, since an interval this disk missed may have dropped it and built keep on an older version. It returns the newest version it keeps, 0 for none. Dropped records stay in the log until recovery supersedes their blocks, and the caller numbers the chunk's next versions from a later interval, since members may have logged the dropped ones. It returns ErrUnresolved, settling nothing, while a write or punch of the chunk waits to be ordered or has records neither durable nor failed.
func (s *Store) Settle(ctx *core.Context, pool core.PoolID, c core.ChunkID, keep uint64, out *Output) (uint64, error) {
	return s.settle(ctx, pool, c, keep, true, out)
}

// DropLeft is Settle keeping nothing but the marked versions, for a PG the table names the disk in no interval of since its last activated one,
// and has the disk's next decision persisted for the chunk's PG log an image entry at the chunk's newest whole version:
// replay holds the dropped records only up to that PG's next marker, which would otherwise settle them at the newest it
// holds, as the disk lists nothing there. The marked ones it maps, as a restart would, so that the disk answers its next
// peering with them. It returns ErrUnresolved also while a decision of the PG is in flight to the log, which marks what it
// keeps once durable.
func (s *Store) DropLeft(ctx *core.Context, pool core.PoolID, c core.ChunkID, out *Output) error {
	if s.deciding(pool, c) && !s.plant.leftDropBesidePersist {
		return ErrUnresolved
	}
	keep := uint64(0)
	if ci, ok := s.chunkOf[PoolChunk{pool, c}]; ok && !s.plant.leftOverMarker {
		marked := s.markedBelow(pool, c)
		for _, oi := range s.chunks[ci].pending {
			if o := &s.ops[oi]; o.req.Gated && !o.dropped && intervalOf(o.version) < marked {
				keep = max(keep, o.version)
			}
		}
	}
	return s.dropAbove(ctx, pool, c, keep, true, out)
}

// dropAbove settles chunk c of pool at keep, leaving what it keeps gated unless commit is set, and has the disk's next
// decision persisted for the chunk's PG pin the drop, as DropLeft says.
func (s *Store) dropAbove(ctx *core.Context, pool core.PoolID, c core.ChunkID, keep uint64, commit bool, out *Output) error {
	if _, err := s.settle(ctx, pool, c, keep, commit, out); err != nil {
		return err
	}
	if pc := (PoolChunk{pool, c}); !s.plant.leftDropInMemory && !slices.Contains(s.leftDrops, pc) {
		s.leftDrops = append(s.leftDrops, pc)
	}
	return nil
}

// DropEnded drops, before the disk answers peering of PG pg of pool's pgs PGs, each punch it ordered as the PG's primary for a
// purger or sweeper that its session table has ended since, and the chunk's later versions with it. A machine that stood
// still through a metadata restore orders such a punch before it hears of the restore, and with every member that lacks it
// away, peering would complete it and free a chunk of a restored file. Nobody was answered for it: this run of the store
// ordered it and has it uncommitted, which one that replay holds does not say, so that stays. To peering the disk then is one that lost
// the record in a crash, and the drop is pinned as DropLeft's is. Chunks with records not yet resolved wait, as PeerState does. It reports whether it dropped any.
func (s *Store) DropEnded(ctx *core.Context, pool core.PoolID, pg, pgs uint32, out *Output) (dropped bool) {
	if s.unavailable() != nil || len(s.persists) > 0 || s.plant.endedCompletes {
		return false
	}
	for i := range s.chunks {
		cs := &s.chunks[i]
		if !cs.live || cs.pool != pool || len(cs.pending) == 0 || core.PGIndexOf(cs.id.Hash(), pgs) != pg {
			continue
		}
		k := slices.IndexFunc(cs.pending, func(oi int32) bool {
			o := &s.ops[oi]
			return o.kind == opPunch && o.req.Gated && o.req.Version == 0 && !o.committed && !o.dropped && (s.sweepEnded(&o.req, cs.pool, cs.id.Volume) || s.purgeEnded(&o.req))
		})
		if k < 0 || intervalOf(s.ops[cs.pending[k]].version) < s.markedBelow(pool, cs.id) {
			continue
		}
		// Refused only for a record not yet resolved, for which PeerState refuses too, and the disk answers later.
		dropped = s.dropAbove(ctx, pool, cs.id, s.ops[cs.pending[k]].prevVer, false, out) == nil || dropped
	}
	return dropped
}

// deciding reports whether a decision of chunk c's PG is in flight to the log.
func (s *Store) deciding(pool core.PoolID, c core.ChunkID) bool {
	e := disklog.Entry{Pool: pool, Chunk: c}
	return slices.ContainsFunc(s.persists, func(oi int32) bool {
		items := s.ops[oi].items
		d := &items[len(items)-1].entry
		return d.Kind == disklog.EntryDecision && ofPG(&e, d.Pool, d.Owner, uint32(d.Length))
	})
}

// logTimer hands TrimTimer to the log, or to the recovery that has not opened it yet.
func (s *Store) logTimer(ctx *core.Context, ev *core.Event, out *Output) {
	switch {
	case s.rec != nil:
		s.rec.OnEvent(ctx, ev, &s.lout)
	case s.log != nil:
		s.log.OnEvent(ctx, ev, &s.lout)
	}
	s.pump(ctx, out)
}

// recoveryFailed ends the store's start with err: it serves nothing from then on.
func (s *Store) recoveryFailed(ctx *core.Context, err error) {
	if s.rec != nil {
		_ = s.rec.Close(ctx)
	}
	s.phase, s.err = failed, err
}

// passLost decides, before recovery writes over any lost record, whether the store opens past those replay found.
func (s *Store) passLost(ctx *core.Context) {
	err := s.provenSlotHeads()
	if lsn := s.loseRounds(); err == nil && lsn != 0 {
		err = &disklog.CorruptError{LSN: lsn}
	}
	if err == nil {
		err = s.forgets()
	}
	if err == nil {
		err = s.rec.PassLost(ctx, s.replayLSN, s.ix.Reads, &s.lout)
	}
	if err != nil {
		s.recoveryFailed(ctx, err)
	}
}

// forgets fails the open on a block that may have held the newest record the disk acknowledged where no lost record covers what lay there: a
// Raft round of a replica that none halts, as a replica cannot forget a round it acknowledged, or a client write when every PG would take the
// disk's word that it holds all it acknowledged (chunkLost).
func (s *Store) forgets() error {
	if s.raft != nil && s.raft.Unhalted() {
		if err := s.rec.Forgets(true); err != nil {
			return err
		}
	}
	if s.chunkLost() == 0 {
		return s.rec.Forgets(false)
	}
	return nil
}

// recoveredLog is the log a recovery opened. Past a lost record that may hold what the index
// replays (chunkLost) the store answers peering of every PG as lost until it persists that PG's
// next decision (LostPG), whatever restarts come first. A store hosting Raft shards halts the
// replica of each round a lost record holds (raftshard.Host.Lose), as a replica cannot forget a
// round it acknowledged, and fails as on a corrupt log when it cannot tell whose rounds a lost
// record held or a hosted shard needs one.
func (s *Store) recoveredLog(ctx *core.Context) (*disklog.Log, error) {
	if err := s.provenSlotHeads(); err != nil {
		return nil, err
	}
	if err := s.takeDecisions(math.MaxUint64); err != nil {
		return nil, err
	}
	s.doubt = s.keepDoubt(s.rec.Doubted())
	s.lost.lsn, s.lost.overwritten, s.lost.givenUp = s.chunkLost(), s.rec.Overwritten(), s.rec.GivenUp()
	s.lost.outranked = nil
	for _, l := range s.rec.Outranked() {
		s.lost.outranked = append(s.lost.outranked, l.LSN)
	}
	log, err := s.rec.Log(ctx)
	if err != nil {
		return nil, err
	}
	if s.lost.lsn != 0 {
		s.ix.MarkLost(log.DurableLSN())
		for i := range s.lost.decided {
			s.ix.LostDecided(&s.lost.decided[i], math.MaxUint64)
		}
	}
	s.keepLost()
	return log, nil
}

// keepLost keeps in the index the chunks replay found named after a lost record, but those of a PG
// whose replayed decision ended its lostness, and opens with all the index keeps so: once a
// checkpoint passes the record, the next replay no longer finds it.
func (s *Store) keepLost() {
	if s.lost.lsn != 0 {
		s.noteGaps(nil)
		s.passedLost()
		s.outrankedLost()
	}
	// doubted is whether each chunk named after the record may rest on it, as one with an entry there that is no write or
	// punch, whose versions tell nothing.
	doubted := map[PoolChunk]bool{}
	for i := range s.lost.after {
		if e := &s.lost.after[i]; !heldKind(e.Kind) {
			doubted[PoolChunk{e.Pool, e.Chunk}] = true
		}
	}
	for _, e := range s.lost.after {
		c := PoolChunk{e.Pool, e.Chunk}
		d, ok := doubted[c]
		if !ok {
			d = s.plant.proofIgnored || !s.unbroken(e.Pool, e.Chunk, s.heldOf(c), true)
			doubted[c] = d
		}
		if !d {
			continue
		}
		if !slices.ContainsFunc(s.lost.decided, func(d disklog.Entry) bool { return ofPG(&e, d.Pool, d.Owner, uint32(d.Length)) }) {
			s.ix.KeepLost(e.Pool, e.Chunk, e.Version)
		}
	}
	s.lost.after = s.ix.Lost(s.lost.after[:0])
}

// unbroken reports whether chunk c, only written and punched since the PG's newest decision, had nothing in a lost record that
// the disk would miss, so that it holds the chunk whole all the same; at is where held keeps its items (heldOf). The decision was
// logged before the record, so at it the disk held the kept version or listed the chunk, and it still lists nothing. A disk takes a
// chunk's versions of that interval without a gap, so those it holds are all when each has the number after the one before, starting
// at the interval's first or after the one the index maps, and each write is there in full (unbrokenWrite). Entries of versions the
// index replay started from maps whole count for nothing, as replay leaves them out (unindexed). The newest write of a chunk with no
// entry after a lost record may lack its end, as the disk reports that one not whole in any case, but not every block, as then it does not.
func (s *Store) unbroken(pool core.PoolID, c core.ChunkID, at []int32, after bool) bool {
	const finest = 1 << 31
	pg := core.PGIndexOf(c.Hash(), finest)
	in := s.ix.Decided(pool, pg, finest)
	ch, _ := s.ix.Chunk(pool, c)
	if in == 0 || ch.ListedIn != 0 || ch.Whole != ch.Version ||
		slices.ContainsFunc(s.lost.marks, func(d disklog.Entry) bool {
			return d.Pool == pool && core.PGIndexOf(c.Hash(), uint32(d.Length)) == d.Owner
		}) {
		return false
	}
	last := max(ch.Version, MakeVersion(in, 0))
	for len(at) > 0 {
		v, n := s.held[at[0]].entry.Version, 1
		for n < len(at) && s.held[at[n]].entry.Version == v {
			n++
		}
		w := at[:n]
		at = at[n:]
		if v <= s.indexed[PoolChunk{pool, c}] {
			continue
		}
		ok, ended := s.unbrokenWrite(w, after)
		if v != last+1 || !ok || !ended && (after || len(at) > 0 || len(w) == 1) {
			return false
		}
		last = v
	}
	return true
}

// unbrokenWrite reports whether the held items at w, all of one version, are a write with nothing missing from its start to its last
// entry found, and whether that is the write's last. The blocks must follow each other, and an entry must name the writer. That entry
// does not say where the write begins, so unless the first blocks found start the chunk, where they lie must tell that none came
// before them. For a chunk named after a lost record (after), they must lie in the writer's own record. The next one is not enough:
// once a restart left the lost blocks out, the store may log the writer and the blocks after them again in two records that follow
// each other.
//
// A chunk with no entry after a lost record misses only what was logged again and lost past all that is left of it. The store logs
// again the oldest entry it holds (oldestHeld), so a write's entries lie in the order of the write turned round: some of its later
// ones, then the writer and the first ones. First blocks lost past the rest thus leave the writer last, and a writer found before the
// blocks left misses nothing. That holds only while the order does. A restart breaks it that finds an older record in place of a lost
// one, though nothing is missing yet, and the next loss would not show: so such a write is doubted at once. No test holds three
// things here. Only a corrupt log has blocks after a write's last entry. The sort, and Last among the turns, only spare a copy doubt.
func (s *Store) unbrokenWrite(w []int32, after bool) (ok, ended bool) {
	writer := &s.held[w[0]]
	if writer.entry.Kind != disklog.EntryWriter {
		return false, false
	}
	parts := slices.Clone(w[1:])
	slices.SortFunc(parts, func(a, b int32) int { return cmp.Compare(s.held[a].entry.First, s.held[b].entry.First) })
	turns, prev := 0, writer
	for k, i := range parts {
		it := &s.held[i]
		switch {
		case k == 0 && it.entry.First > 0 && (it.lsn < writer.lsn || after && it.lsn != writer.lsn):
			return false, false
		case k > 0 && (prev.entry.Last || it.entry.First != prev.entry.First+prev.entry.Count):
			return false, false
		}
		if it.lsn < prev.lsn {
			turns++
		}
		prev = it
	}
	if turns > 1 || turns == 1 && prev.entry.Last && prev.lsn >= writer.lsn {
		return false, false
	}
	return true, prev.entry.Last
}

func ofPG(e *disklog.Entry, pool core.PoolID, pg, pgs uint32) bool {
	return e.Pool == pool && core.PGIndexOf(e.Chunk.Hash(), pgs) == pg
}

// chunkLost is the first record replay passed as lost so far that may hold what the index needs,
// 0 for none: one past the index's replay LSN whose header no read found or holds more than blobs,
// which the index never replays, or else the record of a decision found too late to take (passed).
func (s *Store) chunkLost() uint64 {
	for _, l := range s.rec.LostRecords() {
		if s.indexNeeds(&l) {
			return l.LSN
		}
	}
	for _, l := range s.rec.Outranked() {
		if s.indexNeeds(&l) {
			return l.LSN
		}
	}
	if len(s.lost.passed) > 0 {
		return s.lost.passed[0].Durable + 1
	}
	return 0
}

func (s *Store) indexNeeds(l *disklog.LostRecord) bool {
	return l.LSN > s.replayLSN && !l.OnlyBlobs()
}

// loseRounds tells the Raft host of each record replay passed as lost since the last call, before
// the events past it, and returns the LSN of the first the store cannot open past, 0 for none:
// one whose header no read found, which may hold a round any replica acknowledged, or one holding
// a round of a hosted shard that needs it. It may tell of an outranked one (Recovery.Outranked) after rounds past it: those the
// replica took since the start that did not see it, and it halts all the same.
func (s *Store) loseRounds() uint64 {
	if s.raft == nil {
		return 0
	}
	ls, out := s.rec.LostRecords(), s.rec.Outranked()
	for _, l := range slices.Concat(ls[s.lost.told:], out) {
		ok := l.Entries != nil
		for _, e := range l.Entries {
			ok = (!e.IsRaft() || s.raft.Lose(e.Owner, l.LSN)) && ok
		}
		if !ok && s.lost.fail == 0 {
			s.lost.fail = l.LSN
		}
	}
	s.lost.told = len(ls)
	return s.lost.fail
}

// lostRecord is what the store knows of a lost record its replay passed: its LSN, 0 for none; every
// entry logged after it that names a chunk, as the chunk's image may rest on what the record held
// (a recovery logs its blocks and its RecoveredEntry in separate records), with those the index kept
// from earlier restarts; the decision markers replayed after it (marks), which lostReplayClears takes for the end of the
// PG's lostness (decided). The
// index keeps which PGs are lost (Index.LostPG). told counts the lost records the Raft host was told of, and fail is the first the store cannot open past.
type lostRecord struct {
	lsn, fail uint64
	told      int
	after     []disklog.Entry
	marks     []disklog.Entry
	decided   []disklog.Entry
	// passed is the decisions recovery found damaged only once replay was past them (takeDecisions).
	passed []disklog.TakenDecision
	// headerless is Headerless's LSN, overwritten Overwritten's blocks, and givenUp GivenUp's.
	headerless           uint64
	overwritten, givenUp []disklog.LostAt
	// outranked is the LSNs of Recovery.Outranked.
	outranked []uint64
}

// noteLost keeps the entries naming a chunk of a replayed record logged after the lost record, and
// in the index each replayed decision logged since an earlier restart found the disk lost.
func (s *Store) noteLost(ev *disklog.Event) {
	lost := s.chunkLost()
	past := lost != 0 && ev.LSN >= lost // A lost record is never replayed: at its LSN is a decision takeDecisions replays, logged after it.
	for i := range ev.Entries {
		switch e := &ev.Entries[i]; {
		case e.Kind == disklog.EntryDecision:
			s.ix.LostDecided(e, ev.LSN)
			if past {
				s.noteGaps(e)
				s.lost.marks = append(s.lost.marks, *e)
				s.keepDoubts(e)
			}
			if past && s.plant.lostReplayClears {
				s.lost.decided = append(s.lost.decided, *e)
			}
		case past && e.Kind != disklog.EntryBlob:
			s.lost.after = append(s.lost.after, *e)
		}
	}
}

// noteGaps takes for named after the lost record each chunk replay holds entries of that is not unbroken: of decision marker d's PG,
// before the marker settles them, or with a nil d of all. The lost record may have held an entry logged again whose chunk has
// no entry after it: what is left are parts of the write not logged again yet, or newer writes.
func (s *Store) noteGaps(d *disklog.Entry) {
	if s.plant.gapsUnseen {
		return
	}
	var at []int32
	for i := range s.held {
		if e := &s.held[i].entry; d == nil || ofPG(e, d.Pool, d.Owner, uint32(d.Length)) {
			at = append(at, int32(i))
		}
	}
	chunkOf := func(i int32) PoolChunk { return PoolChunk{s.held[i].entry.Pool, s.held[i].entry.Chunk} }
	// By place within a chunk, which is the order held keeps its items in.
	slices.SortFunc(at, func(i, j int32) int {
		a, b := chunkOf(i), chunkOf(j)
		return cmp.Or(cmp.Compare(a.Pool, b.Pool), compareChunk(a.Chunk, b.Chunk), cmp.Compare(i, j))
	})
	for len(at) > 0 {
		c, n := chunkOf(at[0]), 1
		for n < len(at) && chunkOf(at[n]) == c {
			n++
		}
		if !s.unbroken(c.Pool, c.Chunk, at[:n], false) {
			s.lost.after = append(s.lost.after, s.held[at[n-1]].entry)
		}
		at = at[n:]
	}
}

// keepDoubts takes the chunks of decision marker e's PG that the index keeps in doubt for named after the lost record, before
// the marker ends that doubt: the decision listed each it kept, but its list is logged before the marker, and the lost record
// may have held it.
func (s *Store) keepDoubts(e *disklog.Entry) {
	if s.plant.markerEndsDoubt {
		return
	}
	for _, d := range s.ix.Doubts(s.ix.Lost(nil)) {
		if ofPG(&d, e.Pool, e.Owner, uint32(e.Length)) {
			s.lost.after = append(s.lost.after, d)
		}
	}
}

// LostLSN is the LSN of the lost record the store's replay passed, 0 for none.
func (s *Store) LostLSN() uint64 { return s.lost.lsn }

// Rereading is a block of the log the store's recovery waits to read again, 0 for none.
func (s *Store) Rereading() core.LBA {
	if s.rec == nil {
		return 0
	}
	return s.rec.Rereading()
}

// Overwritten is each lost record the store's recovery gave up for good, with each block it wrote over (disklog.Recovery.PassLost).
func (s *Store) Overwritten() []disklog.LostAt { return s.lost.overwritten }

// GivenUp is Overwritten and what earlier starts gave up that the log still shows (disklog.Recovery.GivenUp).
func (s *Store) GivenUp() []disklog.LostAt { return s.lost.givenUp }

// Outranked is the LSN of each record the store's recovery found whole that an earlier start did not see, and so counts as lost (disklog.Recovery.Outranked).
func (s *Store) Outranked() []uint64 { return s.lost.outranked }

// Headerless is the LSN of the first record the store's recovery erased as a round in flight with no
// header of its segment before it, 0 for none (disklog.Recovery.Headerless).
func (s *Store) Headerless() uint64 { return s.lost.headerless }

// LostPG reports whether the store answers peering of PG pg of pool's pgs PGs as lost: a replay
// passed a lost record, and the store has persisted no decision of the PG since; false while it does not serve.
func (s *Store) LostPG(pool core.PoolID, pg, pgs uint32) bool {
	return s.unavailable() == nil && s.ix.LostPG(pool, pg, pgs)
}

// Decided is the newest interval whose decision the store persisted for PG pg of pool's pgs PGs: 0 for none, and while it does not serve.
func (s *Store) Decided(pool core.PoolID, pg, pgs uint32) uint32 {
	if s.unavailable() != nil {
		return 0
	}
	return s.ix.Decided(pool, pg, pgs)
}

// doubted keeps the chunk writes replay dropped as a torn tail, as items of their versions, but for those of an
// interval before the newest decision the disk persisted for their PG: written after that marker, such a write is a
// recovery's copy of a version the decision settled, and the chunk stays listed for it.
func (s *Store) doubted(es []disklog.Entry) []item {
	d := s.doubt[:0]
	const finest = 1 << 31
	for _, e := range es {
		if intervalOf(e.Version) >= s.ix.Decided(e.Pool, core.PGIndexOf(e.Chunk.Hash(), finest), finest) {
			d = append(d, item{entry: e})
		}
	}
	return d
}

// undoubt forgets the versions in doubt of the PG whose decision marker e the disk persisted: the
// decision kept such a version and lists the chunk for it, or dropped it.
func (s *Store) undoubt(e *disklog.Entry) {
	if e.Kind != disklog.EntryDecision {
		return
	}
	s.doubt = slices.DeleteFunc(s.doubt, func(it item) bool {
		return it.entry.Pool == e.Pool && core.PGIndexOf(it.entry.Chunk.Hash(), uint32(e.Length)) == e.Owner
	})
	s.ix.LostDecided(e, s.log.DurableLSN())
}

// peerDoubt folds the versions in doubt of PG pg into its report among dst[from:], those of the page on takes, adding one for a
// chunk the report does not name: those replay dropped as a torn tail, and the chunks written after
// a lost record, which it holds whole at no version.
func (s *Store) peerDoubt(dst []ChunkPeer, from int, pool core.PoolID, pg, pgs uint32, on func(core.ChunkID) bool) []ChunkPeer {
	for i := range s.doubt {
		dst = foldDoubt(dst, from, &s.doubt[i].entry, pool, pg, pgs, false, on)
	}
	if s.LostPG(pool, pg, pgs) {
		for i := range s.lost.after {
			dst = foldDoubt(dst, from, &s.lost.after[i], pool, pg, pgs, true, on)
		}
	}
	return dst
}

func foldDoubt(dst []ChunkPeer, from int, e *disklog.Entry, pool core.PoolID, pg, pgs uint32, unwhole bool, on func(core.ChunkID) bool) []ChunkPeer {
	if !ofPG(e, pool, pg, pgs) || !on(e.Chunk) {
		return dst
	}
	j := slices.IndexFunc(dst[from:], func(c ChunkPeer) bool { return c.Chunk == e.Chunk })
	if j < 0 {
		dst = append(dst, ChunkPeer{Chunk: e.Chunk})
		j = len(dst) - 1 - from
	}
	c := &dst[from+j]
	c.Doubt = max(c.Doubt, e.Version)
	if unwhole {
		c.Whole = 0
	}
	return dst
}

// Persist logs the missing list the peering of interval decided for PG pg of pool's pgs PGs,
// each chunk's kept version, as an ahead entry where the disk lists nothing and holds the chunk whole above it, gated or not, or was only ahead before and holds it whole at it or above, then an image entry for each chunk of image, which settles the chunk at its version but lists nothing, or, for a chunk of missing too, says that version was never served,
// and one at the newest whole version of each other chunk of the PG that DropLeft dropped versions of, and after it the PG's decision marker, and answers id once all are
// durable, as the index takes them together: replay after a crash takes a list only with its
// marker, so a disk persists a decision whole or not at all. A PG count that is not a power of two,
// a PG or interval that does not exist or a chunk outside the PG is refused with ErrRange; one with
// no room fails with NoSpace, making the store Full. Once the list is durable, each listed or imaged chunk's gated
// versions that its kept version does not keep are dropped, as replay drops them at the marker; those it keeps wait for Settle.
func (s *Store) Persist(ctx *core.Context, id uint64, pool core.PoolID, pg, pgs, interval uint32, missing, image []ChunkVersion, out *Output) {
	s.persist(ctx, id, disklog.DecisionEntry(pool, pg, pgs, interval), missing, image, out)
}

// persist is Persist of decision marker d, which says whether an operator gave the PG up whole before it (decideDoubt).
func (s *Store) persist(ctx *core.Context, id uint64, d disklog.Entry, missing, image []ChunkVersion, out *Output) {
	pool, pg, pgs, interval := d.Pool, d.Owner, uint32(d.Length), d.Interval
	err := s.unavailable()
	if err == nil && (core.CheckPGCount(pgs) != nil || pg >= pgs || interval == 0 || Reserved(pool) ||
		slices.ContainsFunc(slices.Concat(missing, image), func(m ChunkVersion) bool { return core.PGIndexOf(m.Chunk.Hash(), pgs) != pg })) {
		err = ErrRange
	}
	if err != nil {
		out.Replies = append(out.Replies, Reply{ID: id, Err: err})
		return
	}
	oi := s.newOp(opPersist, Request{ID: id})
	o := &s.ops[oi]
	lost := s.LostPG(pool, pg, pgs)
	for i, m := range slices.Concat(missing, image) {
		e := disklog.MissingEntry(pool, m.Chunk, m.Version, interval)
		if ch, _ := s.ix.Chunk(pool, m.Chunk); i >= len(missing) {
			e.Kind = disklog.EntryImage
		} else if whole := s.newestWhole(pool, m.Chunk); !lost && (ch.ListedIn == 0 && whole > m.Version || ch.Ahead && whole >= m.Version) {
			e.Kind = disklog.EntryAhead
		}
		o.items = append(o.items, item{entry: e})
	}
	for _, lc := range s.leftDrops {
		if lc.Pool == pool && core.PGIndexOf(lc.Chunk.Hash(), pgs) == pg && !slices.ContainsFunc(o.items, func(it item) bool { return it.entry.Chunk == lc.Chunk }) {
			e := disklog.MissingEntry(pool, lc.Chunk, s.newestWhole(pool, lc.Chunk), interval)
			e.Kind = disklog.EntryImage
			o.items = append(o.items, item{entry: e})
		}
	}
	o.items = append(o.items, item{entry: d})
	s.submitPersist(ctx, oi, out)
}
