package chunkstore

import (
	"bytes"
	"encoding/binary"
	"math/bits"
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
	// stoodDoubt: the disk holds a punch of a purger or sweeper the restore ended, which another member may lack.
	stoodDoubt stood = iota + 1
	// stoodLed: it led the interval it last decided and dropped each such punch it ordered and nobody was answered for.
	stoodLed
)

// stoodPlants: stoodForgotten keeps no record of a metadata restore the node stood still through, standsRefused has the log refuse that many, for want of room. termForgetsDoubt
// has a purger's newer term forget every punch of an older one.
type stoodPlants struct {
	stoodForgotten, termForgetsDoubt bool
	standsRefused                    int
}

// standsThrough reports whether session table t tells the store, which holds an older one, of a metadata restore: the
// store's node stood still through it, as a restarted store holds no table.
func (s *Store) standsThrough(t *SessionTable) bool {
	return t.newer(&s.fence) && s.fence.Purgers != 0 && t.Purgers > s.fence.Purgers && !s.plant.stoodForgotten
}

// Stand logs that the disk's node stood still through a metadata restore. The store answers no peering before the record is
// durable, and answers id once it is or its log refused it, which for want of room makes the disk full, as a refused decision does.
func (s *Store) Stand(ctx *core.Context, id uint64, out *Output) {
	err := s.unavailable()
	if s.plant.standsRefused > 0 {
		s.plant.standsRefused--
		s.full = true
		err = disklog.ErrNoSpace
	}
	if err != nil {
		out.Replies = append(out.Replies, Reply{ID: id, Err: err})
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
// this disk leads then: it knows of every punch it ordered in them whether anyone was answered. What it answered peering before says nothing of this.
func (r *Replica) stands(ctx *core.Context, t *SessionTable) {
	if !r.st.standsThrough(t) {
		return
	}
	r.led, r.ledRun = r.led[:0], r.run
	for i := range r.leads {
		if l := &r.leads[i]; l.active {
			p, _ := r.table.entry(l.pg)
			r.led = append(r.led, ledPG{pgInterval{l.pg, l.interval}, uint32(len(p.PGs))})
		}
	}
	r.stand(ctx)
	if !r.plant.standsSilent {
		r.answerAnew()
	}
}

// ledPG is a PG's interval this disk led and its pool's PG count then: after a split its number is another PG's.
type ledPG struct {
	pgInterval
	pgs uint32
}

// standing is the record that this disk's node stood still through a metadata restore, until the store logged it: the store's request, 0 for
// none, the run it was made in, and when, after a refusal.
type standing struct {
	id, run uint64
	refused core.Tick
}

func (r *Replica) stand(ctx *core.Context) {
	r.peerID++
	r.standing = standing{id: persistBit | r.peerID, run: r.run}
	r.st.Stand(ctx, r.standing.id, &r.sout)
}

// standLogged takes the store's answer to the record.
func (r *Replica) standLogged(ctx *core.Context, err error) {
	if err == nil || r.plant.standForgotten {
		r.standing = standing{}
		return
	}
	r.standing.refused = ctx.Now
}

// standsLogged reports whether the store holds the record, if there is one to hold, before which this disk answers no peering. One the log
// refused, as a full one does, or a run of the store took with it, goes again, with the asks that wait for it: each is asked again after RetryAfter.
func (r *Replica) standsLogged(ctx *core.Context) bool {
	s := &r.standing
	if s.id != 0 && (s.run != r.run || s.refused != 0 && ctx.Now-s.refused >= RetryAfter) {
		r.stand(ctx)
	}
	return s.id == 0
}

// answerAnew takes back what this disk answered its own undecided peerings before it heard of the restore, and has it answer again. A list another
// primary made from such an answer it takes: that primary's disk has persisted the decision by then, which a refusal would not undo.
func (r *Replica) answerAnew() {
	for i := range r.leads {
		l := &r.leads[i]
		if l.peer == nil || l.peer.decided {
			continue
		}
		if j := slices.IndexFunc(l.peer.replies, func(p peerReply) bool { return p.disk == r.cfg.Disk }); j >= 0 {
			l.peer.replies = slices.Delete(l.peer.replies, j, j+1)
			l.peer.gathers = append(l.peer.gathers, gather{disk: r.cfg.Disk})
			r.judge(l)
			r.pager.due = true
		}
	}
}

// stood is what this disk answers peering of pg, among pgs PGs, whose newest persisted decision is of interval decided.
func (r *Replica) stood(pg core.PGID, pgs, decided uint32) stood {
	switch {
	case !r.st.Stood(pg.Pool, pg.Index, pgs):
		return 0
	case r.ledRun == r.run && slices.Contains(r.led, ledPG{pgInterval{pg, decided}, pgs}):
		return stoodLed
	case !r.st.holdsEnded(pg.Pool, pg.Index, pgs, decided):
		return 0
	}
	return stoodDoubt
}

// holdsEnded reports whether the disk logged a punch in interval k of PG pg of pool's pgs PGs for a purger its session table ended or for any sweeper, and that
// sender did not name a later one as its oldest: held back undecided, or mapped with its entry still in the resend table. A sender that gave a punch up unanswered
// does so too, and its later one then speaks for both: a sweeper's for every volume, listed still or not.
func (s *Store) holdsEnded(pool core.PoolID, pg, pgs, k uint32) bool {
	ended := func(session uint64, c core.ChunkID) bool {
		rq := Request{Session: session}
		return core.PGIndexOf(c.Hash(), pgs) == pg && (s.purgeEnded(&rq) || sweeps(session))
	}
	for i := range s.chunks {
		cs := &s.chunks[i]
		if cs.pool == pool && slices.ContainsFunc(cs.pending, func(oi int32) bool {
			o := &s.ops[oi]
			return !o.dropped && intervalOf(o.version) == k && slices.ContainsFunc(o.items, func(it item) bool {
				return it.entry.Kind == disklog.EntryWriter && ended(it.entry.Session, cs.id)
			})
		}) {
			return true
		}
	}
	x := s.ix
	top := bits.TrailingZeros32(pgs)
	for l := top; l >= 0; l-- {
		x.lo = x.resendPrefix(x.lo[:0], pool, uint8(l), pg>>(top-l))
		x.tree.Iter(&x.it)
		for ok := x.it.SeekGE(x.lo); ok && bytes.HasPrefix(x.it.Key(), x.lo); ok = x.it.Next() {
			key, v := x.it.Key(), x.it.Value()
			if len(key) == resendKeySize && len(v) == resendValueSize && intervalOf(binary.LittleEndian.Uint64(v[core.ChunkIDSize:])) == k &&
				ended(binary.BigEndian.Uint64(key[len(x.lo):]), core.ChunkIDFromBytes([core.ChunkIDSize]byte(v))) {
				return true
			}
		}
	}
	return false
}

// inDoubt is the interval whose punches peering of e's interval cannot tell apart yet, 0 for none: the newest one a disk that answered decided, while
// each up member of it that answered holds a punch the restore ended (stoodDoubt). One that says anything else settles it: it lacks the punch, which drops it,
// dropped what it ordered itself, or was stopped for the restore, so what it holds was logged before that. A disk answering lost settles nothing.
func (r *Replica) inDoubt(e *PGEntry, replies []peerReply) uint32 {
	var k uint32
	for i := range replies {
		if vouches(&replies[i], r.plant) {
			k = max(k, replies[i].decided)
		}
	}
	if k != e.Interval && !r.peers(e, k) || r.plant.stoodUnheld {
		return 0
	}
	doubt := false
	for i := range replies {
		p := &replies[i]
		switch {
		case p.decided != k || !upIn(e, p.disk, k):
		case p.stood == stoodDoubt:
			doubt = true
		case vouches(p, r.plant):
			return 0
		}
	}
	if !doubt {
		return 0
	}
	return k
}

// held appends the disks peering of e's interval waits for as an interval is in doubt (inDoubt): each up member of it has to say whether it
// logged the punch too.
func (r *Replica) held(e *PGEntry, replies []peerReply, dst []uint32) []uint32 {
	for _, m := range membersIn(e, r.inDoubt(e, replies)) {
		if m.Mark == MarkUp && !slices.ContainsFunc(replies, func(p peerReply) bool { return p.disk == m.Disk }) {
			dst = append(dst, m.Disk)
		}
	}
	return dst
}

// speechless is the disks that answered the lead's undecided peering and cannot say what the PG keeps, in ascending order: those answering
// lost and, while it waits for a member of an interval in doubt, the members of that which answered. The leader takes a give-up
// once each up member of an interval is one of them or gone (stopped), so a wait for a disk that is lost for good ends as any other does.
func (r *Replica) speechless(l *lead) []uint32 {
	ds := l.peer.lost()
	if len(r.PeeringHeld(l.pg, l.interval)) == 0 || r.plant.heldForEver {
		return ds
	}
	_, e := r.table.entry(l.pg)
	k := r.inDoubt(e, l.peer.replies)
	for i := range l.peer.replies {
		if d := l.peer.replies[i].disk; upIn(e, d, k) && !slices.Contains(ds, d) {
			ds = append(ds, d)
		}
	}
	slices.Sort(ds)
	return ds
}

// doubted reports whether version v may be, or rest on, a punch that a metadata restore ended before anyone was answered: a disk
// that answered stood still through the restore and decided nothing since v's interval.
func doubted(replies []peerReply, v uint64) bool {
	return slices.ContainsFunc(replies, func(p peerReply) bool { return p.stood == stoodDoubt && p.decided == intervalOf(v) })
}

// withholds reports whether the disk holds a punch of an ended purger or sweeper in PG pg of pool's pgs PGs from interval k, the
// one it last decided, or cannot tell: a PG that split since had its punches forgotten by a later one in the other half.
func (s *Store) withholds(pool core.PoolID, pg, pgs, k uint32) bool {
	return s.ix.decidedBeforeSplit(pool, pg, pgs) || s.holdsEnded(pool, pg, pgs, k)
}

// withholdEnded drops from images, in the order of chunks as Store.Images makes them, each chunk's newest whole version: the disk
// holds a punch of an ended purger or sweeper, or may (withholds), which that version may be or rest on, so peering takes it
// in no other's place (heldAbove). A decision that keeps the version for itself needs no image to leave its holder off (leftOff).
func withholdEnded(chunks []ChunkPeer, images []ChunkVersion) []ChunkVersion {
	i := 0
	return slices.DeleteFunc(images, func(v ChunkVersion) bool {
		for chunks[i].Chunk != v.Chunk {
			i++
		}
		return v.Version == chunks[i].Whole
	})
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
