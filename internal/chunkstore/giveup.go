package chunkstore

import (
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

var (
	// ErrGiveUpCandidate reports a give-up of a PG with a member down or in maintenance whose disk is not gone, which may hold what the PG lacks.
	ErrGiveUpCandidate = errors.New("chunkstore: a member down or in maintenance may still return")
	// ErrNothingLost reports a give-up of a PG whose current interval is neither stopped nor left chunks unfound.
	ErrNothingLost = errors.New("chunkstore: the PG is neither stopped nor has unfound chunks")
)

// plantGiveUp is the give-up bugs the seeded give-up run plants in the control plane's check. A test
// that sets it stays sequential and resets it, so no parallel test, which starts after every
// sequential one, runs with the bugs planted.
var plantGiveUp placementPlants

// CheckGiveUp is the give-up of PG pg's current interval as the leader commits it, from e, pg's committed entry, gone, which
// tells the disks the record has gone, and lead, the latest report of pg's primary or nil: every chunk of the PG if the
// interval never activated and is stopped, as no disk of an interval its peering needs can answer for it, else the unfound chunks lead names, which every node drops.
func CheckGiveUp(pg core.PGID, e *PGEntry, gone func(disk uint32) bool, lead *LeadState) (PGGiveUp, error) {
	return checkGiveUp(pg, e, gone, lead, plantGiveUp)
}

func checkGiveUp(pg core.PGID, e *PGEntry, gone func(uint32) bool, lead *LeadState, plant placementPlants) (PGGiveUp, error) {
	if i := slices.IndexFunc(e.Members, func(m Member) bool { return m.Mark != MarkUp && !gone(m.Disk) }); i >= 0 && !plant.giveUpWithCandidate {
		return PGGiveUp{}, fmt.Errorf("%w: disk %d", ErrGiveUpCandidate, e.Members[i].Disk)
	}
	active := lead != nil && lead.Interval == e.Interval && lead.Active
	activated := active || e.Activated == e.Interval
	mute := gone
	if lead != nil && lead.Interval == e.Interval && !plant.lostNotStopped {
		mute = func(d uint32) bool { return gone(d) || slices.Contains(lead.Lost, d) }
	}
	g := PGGiveUp{PG: pg, GiveUp: GiveUp{Interval: e.Interval}}
	switch {
	case !activated && !e.stopped(gone, mute) && !plant.giveUpNotStopped, activated && !plant.giveUpFound && (!active || len(lead.Chunks) == 0):
		if hear := e.mustHear(); !activated && len(hear) > 0 {
			return PGGiveUp{}, fmt.Errorf("%w: after its last give-up it waits to hear from every disk left, %v, and each may hold the only copy of a write: rock-solid explain pg names those still silent; bring them back, and declare one lost only if it is off and will never return", ErrNothingLost, hear)
		}
		return PGGiveUp{}, ErrNothingLost
	case !activated:
		g.All, g.Hear = true, e.left(gone)
	case plant.giveUpFound:
		g.All, g.Drop = true, true
	default:
		g.Drop, g.Chunks = true, slices.Clone(lead.Chunks)
	}
	return g, nil
}

// Entry is PG pg's entry in t, nil if t lacks it.
func (t *Table) Entry(pg core.PGID) *PGEntry {
	_, e := t.entry(pg)
	return e
}

// stopped reports whether e's current interval never activated and an interval its peering needs (peersFrom) with
// min_live live members and one up, has only up members that are mute, gone or past a lost record, or a disk it must
// hear (mustHear) is gone.
func (e *PGEntry) stopped(gone, mute func(uint32) bool) bool {
	if e.Activated == e.Interval {
		return false
	}
	for _, p := range e.Past {
		x := PGEntry{Members: p.Members}
		if _, up := x.primary(); up && p.Interval >= e.peersFrom() && x.live() >= int(p.MinLive) &&
			!slices.ContainsFunc(p.Members, func(m Member) bool { return m.Mark == MarkUp && !mute(m.Disk) }) {
			return true
		}
	}
	return slices.ContainsFunc(e.mustHear(), gone)
}

// dropBit marks the store requests that drop a chunk a give-up records, numbered apart from the others.
const dropBit = 1 << 62

// giveUpDrop is a chunk this disk drops for a give-up of its PG's intervals up to interval: id is the store's request while it runs.
type giveUpDrop struct {
	pg       core.PGID
	chunk    core.ChunkID
	interval uint32
	id       uint64
}

// noteDrops queues the chunks of each give-up t records that dropping and old does not, as a node that adopts t after old
// drops them, whether or not it saw the table that gave up. A restart's first table queues every one; holdsGivenUp then
// leaves out a chunk dropped already. While the store does not serve its index cannot name a PG's chunks: the replica
// queues none then, and every one of its table once the store serves, as after a restart.
func (r *Replica) noteDrops(old, t *Table) {
	if !r.st.Serving() {
		r.dropsDue = true
		return
	}
	if r.dropsDue {
		old, r.dropsDue = &Table{}, false
	}
	for pi := range t.Pools {
		r.notePoolDrops(old, &t.Pools[pi])
	}
}

func (r *Replica) notePoolDrops(old *Table, p *PoolTable) {
	op := old.pool(p.ID)
	for i := range p.PGs {
		e := &p.PGs[i]
		var seen uint32
		if op != nil && len(op.PGs) == len(p.PGs) {
			seen = op.PGs[i].givenUp()
		}
		pg := core.PGID{Pool: p.ID, Index: uint32(i)}
		for _, g := range e.GiveUps {
			if !g.Drop || g.Interval <= seen {
				continue
			}
			cs := g.Chunks
			if g.All {
				r.peerChunks = r.st.ix.PGChunks(r.peerChunks[:0], p.ID, pg.Index, uint32(len(p.PGs)))
				cs = nil
				for _, c := range r.peerChunks {
					cs = append(cs, c.Chunk)
				}
			}
			for _, c := range cs {
				if !slices.ContainsFunc(r.drops, func(d giveUpDrop) bool { return d.pg == pg && d.chunk == c && d.interval >= g.Interval }) {
					r.drops = append(r.drops, giveUpDrop{pg: pg, chunk: c, interval: g.Interval})
				}
			}
		}
	}
}

// dropGivenUp has the store drop each queued chunk it holds anything of from no later than its give-up's interval, once
// it serves; a chunk that holds nothing of those intervals, as after its drop or with a write since, leaves the queue.
func (r *Replica) dropGivenUp(ctx *core.Context) {
	if !r.st.Serving() {
		return
	}
	if r.dropsDue {
		r.noteDrops(nil, &r.table)
	}
	r.drops = slices.DeleteFunc(r.drops, func(d giveUpDrop) bool { return d.id == 0 && !r.holdsGivenUp(d) })
	for i := range r.drops {
		if d := &r.drops[i]; d.id == 0 {
			r.peerID++
			d.id = dropBit | r.peerID
			r.st.Revert(ctx, d.id, d.pg.Pool, d.chunk, d.interval, &r.sout)
		}
	}
}

// holdsGivenUp reports whether the store holds or lists anything of d's chunk, all of it from no later than d's interval.
func (r *Replica) holdsGivenUp(d giveUpDrop) bool {
	_, cached := r.st.chunkOf[PoolChunk{d.pg.Pool, d.chunk}]
	x, indexed := r.st.ix.Chunk(d.pg.Pool, d.chunk)
	return (cached || indexed) && intervalOf(r.st.Newest(d.pg.Pool, d.chunk)) <= d.interval && !x.after(d.interval)
}

// dropped takes the store's answer to a drop: done, or asked again on the next drain.
func (r *Replica) dropped(rp Reply) {
	if j := slices.IndexFunc(r.drops, func(d giveUpDrop) bool { return d.id == rp.ID }); j >= 0 {
		if rp.Err == nil {
			r.drops = slices.Delete(r.drops, j, j+1)
		} else {
			r.drops[j].id = 0
		}
	}
}

// dropping reports whether a chunk of pg waits for its drop, before which this disk answers no peering of pg.
func (r *Replica) dropping(pg core.PGID) bool {
	return slices.ContainsFunc(r.drops, func(d giveUpDrop) bool { return d.pg == pg })
}

// Revert logs that chunk c, of a PG whose intervals up to interval an operator gave up, goes back to the newest version
// the disk holds whole, as it reports it to peering, its listing cleared, and answers id once that is durable. A chunk
// whose last recovery was logged above that version holds no version whole, since the blocks the recovery copied go
// with it, so it is dropped whole, its entry and every map. Its gated writes and punches above the version kept are
// dropped first; while one of its writes or punches waits to be ordered or has records neither durable nor failed, or
// a member's waits to be mapped, it answers ErrUnresolved, changing nothing.
func (s *Store) Revert(ctx *core.Context, id uint64, pool core.PoolID, c core.ChunkID, interval uint32, out *Output) {
	err := s.unavailable()
	if err == nil && (interval == 0 || Reserved(pool)) {
		err = ErrRange
	}
	var keep uint64
	if err == nil {
		keep = s.newestWhole(pool, c)
		if ch, _ := s.ix.Chunk(pool, c); keep < ch.Recovered || s.unrepaired(pool, c) {
			keep = 0
		}
		if _, err = s.settle(ctx, pool, c, keep, true, out); err == nil {
			if ci, ok := s.chunkOf[PoolChunk{pool, c}]; ok && len(s.chunks[ci].pending) > 0 {
				err = ErrUnresolved
			}
		}
	}
	if err != nil {
		out.Replies = append(out.Replies, Reply{ID: id, Err: err})
		return
	}
	oi := s.newOp(opPersist, Request{ID: id})
	s.ops[oi].items = append(s.ops[oi].items, item{entry: disklog.DroppedEntry(pool, c, keep, interval)})
	s.submitPersist(ctx, oi, out)
}

// revert applies give-up entry e, unless the chunk holds or lists anything later than e's interval: its listing
// cleared and the resend entries above the version e keeps forgotten, or, for version 0, the chunk dropped whole. A
// recovery above the version e keeps is one an older build dropped in memory alone, which this replay just mapped
// again: the chunk is listed at that version, for a refill to replace what it holds. So is one whose copy may miss what a
// lost record held (giveUpLost), which the next give-up takes as it is. A chunk that holds something later
// loses only a listing of no later interval: the index replay started from holds what came after the give-up, and replay has just
// listed the chunk again by a decision before it.
func (x *Index) revert(e *disklog.Entry, lsn uint64) {
	doubted := x.giveUpLost(e, lsn)
	ch, ok := x.Chunk(e.Pool, e.Chunk)
	if !ch.after(e.Interval) && x.Unserved(e.Pool, e.Chunk, ch) {
		x.must(x.tree.Delete(x.key)) // Other disks' listings end too, and one that lists nothing proves no client heard of a version never served.
	}
	if ch.after(e.Interval) {
		if ch.ListedIn <= e.Interval && intervalOf(ch.Listed) <= e.Interval && (x.plant == nil || !x.plant.giveUpSkipped) {
			ch.Listed, ch.ListedIn, ch.Ahead = 0, 0, false
			x.putChunk(e.Pool, e.Chunk, ch)
		}
	} else if e.Version == 0 || !ok {
		x.drop(e.Pool, e.Chunk)
		x.forget(e.Pool, e.Chunk, 0, math.MaxUint32)
	} else {
		ch.Listed, ch.ListedIn, ch.Ahead = 0, 0, false
		if doubted || ch.Recovered > e.Version && (x.plant == nil || !x.plant.revertTrustsCopy) {
			ch.Listed, ch.ListedIn = e.Version, e.Interval
		}
		x.putChunk(e.Pool, e.Chunk, ch)
		x.forget(e.Pool, e.Chunk, e.Version, math.MaxUint32)
	}
	x.dropCopies(e.Pool, e.Chunk)
}
