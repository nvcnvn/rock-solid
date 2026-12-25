package chunkstore

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// StoodPool is the pool ID the index keeps under, laid out as LostPool without its chunks, that the disk's node stood still
// through a metadata restore, and each PG that logged a decision since it heard.
const StoodPool core.PoolID = LostPool - 1

// stood is what a disk's answer to peering says of a metadata restore its node stood still through.
type stood uint8

const (
	// stoodDoubt: the disk may hold a punch of a purger or sweeper the restore ended, which another member lacks.
	stoodDoubt stood = iota + 1
	// stoodLed: it led the interval it last decided and dropped each such punch it ordered and nobody was answered for.
	stoodLed
)

// standsThrough reports whether session table t tells the store, which holds an older one, of a metadata restore: the
// store's node stood still through it, as a restarted store holds no table.
func (s *Store) standsThrough(t *SessionTable) bool {
	return t.newer(&s.fence) && s.fence.Purgers != 0 && t.Purgers > s.fence.Purgers && !s.plant.stoodForgotten
}

// Stand logs that the disk's node stood still through a metadata restore. The store answers no peering before the record is
// durable. A store that does not serve holds no table, so it has nothing to log.
func (s *Store) Stand(ctx *core.Context, id uint64, out *Output) {
	if s.unavailable() != nil {
		return
	}
	oi := s.newOp(opPersist, Request{ID: id})
	s.ops[oi].items = append(s.ops[oi].items, item{entry: disklog.StoodEntry()})
	s.submitPersist(ctx, oi, out)
}

// Stood reports whether the disk's node stood still through a metadata restore and the disk persisted no decision of PG pg
// of pool's pgs PGs since it heard.
func (s *Store) Stood(pool core.PoolID, pg, pgs uint32) bool {
	return s.unavailable() == nil && s.ix.undecidedSince(StoodPool, pool, pg, pgs)
}

// stands has the store log that its node stood still through the restore session table t tells of, and notes the intervals
// this disk leads then: it knows of every punch it ordered in them whether anyone was answered.
func (r *Replica) stands(ctx *core.Context, t *SessionTable) {
	if !r.st.standsThrough(t) {
		return
	}
	r.led, r.ledRun = r.led[:0], r.run
	for i := range r.leads {
		if l := &r.leads[i]; l.active {
			r.led = append(r.led, pgInterval{l.pg, l.interval})
		}
	}
	r.peerID++
	r.st.Stand(ctx, persistBit|r.peerID, &r.sout)
}

// stood is what this disk answers peering of pg, among pgs PGs, whose newest persisted decision is of interval decided.
func (r *Replica) stood(pg core.PGID, pgs, decided uint32) stood {
	switch {
	case !r.st.Stood(pg.Pool, pg.Index, pgs):
		return 0
	case r.ledRun == r.run && slices.Contains(r.led, pgInterval{pg, decided}):
		return stoodLed
	}
	return stoodDoubt
}

// held is the disks peering of e's interval waits for beside those it asks anyway: a disk that answered stood still through a
// metadata restore and may hold a punch the restore ended, so each up member of the interval it decided last has to say
// whether it logged that too. None once the disk that led that interval says it dropped what it ordered, or a decision made
// since, or a give-up, settles it.
func (r *Replica) held(e *PGEntry, replies []peerReply, dst []uint32) []uint32 {
	var k uint32
	for i := range replies {
		if vouches(&replies[i], r.plant) {
			k = max(k, replies[i].decided)
		}
	}
	says := func(s stood) bool {
		return slices.ContainsFunc(replies, func(p peerReply) bool { return p.stood == s && p.decided == k })
	}
	if k != e.Interval && !r.peers(e, k) || !says(stoodDoubt) || says(stoodLed) || r.plant.stoodUnheld {
		return dst
	}
	for _, m := range membersIn(e, k) {
		if m.Mark == MarkUp && !slices.ContainsFunc(replies, func(p peerReply) bool { return p.disk == m.Disk }) {
			dst = append(dst, m.Disk)
		}
	}
	return dst
}

// doubted reports whether version v may be, or rest on, a punch that a metadata restore ended before anyone was answered: a disk
// that answered stood still through the restore and decided nothing since v's interval.
func doubted(replies []peerReply, v uint64) bool {
	return slices.ContainsFunc(replies, func(p peerReply) bool { return p.stood == stoodDoubt && p.decided == intervalOf(v) })
}

// PeeringHeld is the disks pg's peering in interval waits for since a disk that answered stood still through a metadata
// restore (held), while it has not decided.
func (r *Replica) PeeringHeld(pg core.PGID, interval uint32) []uint32 {
	l := r.leadIn(pg, interval)
	if l == nil || l.peer == nil || l.peer.decided {
		return nil
	}
	_, e := r.table.entry(pg)
	return r.held(e, l.peer.replies, nil)
}
