package meta

import (
	"cmp"
	"math"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
)

// Space grants are the "Space grants" of docs/design/file-frontend.md.

// WritebackBuffer is writeback_buffer in blocks: the most one grant gives.
const WritebackBuffer = uint64(256<<20) / core.BlockSize

// ReuseBudget is k, the grants' worth of flushes a daemon reuses its grant for between answered heartbeats.
const ReuseBudget = chunkstore.ReuseBudget

// FillCover is how long after the leader hears a flush reported a disk's fill it receives must
// arrive to include it: a fill is summed at most 100 ms before its heartbeat is sent.
const FillCover = core.Tick(1_000_000)

// PoolBeat is what a session heartbeat says of one pool, in blocks: the node's ask, what it holds
// buffered, the grant it holds, and its cumulative count of blocks flushed.
type PoolBeat struct {
	Pool                         core.PoolID
	Ask, Buffered, Held, Flushed uint64
}

// Issuer is the leader lease that answers session heartbeats: the control-plane group's term and
// the lease's start on its leader's CLOCK_MONOTONIC_RAW, which only grows within a term.
type Issuer struct {
	Term  uint64
	Start core.Tick
}

// PoolGrant is a pool's grant in a session heartbeat's answer, in blocks, or its grants outstanding
// in the answer to a node's report, which also carries its write_limit, 0 for each disk's default,
// its available figure in blocks as of the last step, which statfs reports, and Unheard, the part of
// Grant that stands for mounts the leader has not heard from (Control.Unheard).
type PoolGrant struct {
	Pool       core.PoolID
	Grant      uint64
	WriteLimit uint8
	Available  uint64
	Unheard    uint64
}

// grantEntry is a session's grant in a pool: the ask, buffered blocks, grant held and flush count of
// its newest heartbeat heard, the grant last sent, what the leader counts it at, the grants sent that
// it may hold or still take, by incarnation and request, and whether count is at least
// writeback_buffer because it may still take an answer of an earlier lease.
type grantEntry struct {
	session                                    uint64
	pool                                       core.PoolID
	ask, buffered, grant, count, flushed, held uint64
	sent                                       []sentGrant
	assumed                                    bool
}

// sentGrant is the grant in the answer to heartbeat req of incarnation inc.
type sentGrant struct{ inc, req, grant uint64 }

func cmpSent(a, b sentGrant) int { return cmp.Or(cmp.Compare(a.inc, b.inc), cmp.Compare(a.req, b.req)) }

// took drops the grants sent before the answer to req, once incarnation inc said it took that one: a
// daemon takes no older answer after it. An answer not in e.sent is another leader's, and says nothing
// of which of this one's are still on their way; any plants that it does.
func (e *grantEntry) took(inc, req uint64, any bool) {
	if i, ok := slices.BinarySearchFunc(e.sent, sentGrant{inc: inc, req: req}, cmpSent); ok || any {
		e.sent = slices.Delete(e.sent, 0, i)
	}
}

// send records grant g in the answer to s's heartbeat. Past MaxUnanswered newer heartbeats a daemon
// takes an answer for no grant, and e.held is what it took before.
func (e *grantEntry) send(s sentGrant) {
	i, ok := slices.BinarySearchFunc(e.sent, s, cmpSent)
	if ok {
		e.sent[i].grant = max(e.sent[i].grant, s.grant)
	} else {
		e.sent = slices.Insert(e.sent, i, s)
	}
	if len(e.sent) > MaxUnanswered {
		e.sent = slices.Delete(e.sent, 0, 1)
	}
}

// most is the most the daemon can hold by what it said and what this lease granted it.
func (e *grantEntry) most() uint64 {
	n := max(e.buffered, e.held)
	for _, s := range e.sent {
		n = max(n, s.grant)
	}
	return n
}

// poolGrants is a pool's room for grants as of the last Step, its flushes not yet in the fills
// the leader holds, and its capacity figures and conditions.
type poolGrants struct {
	id         core.PoolID
	writeLimit uint8
	ready      bool
	// copying is whether, as of the last step, the pool's table moves a PG or a PG may still copy
	// to an up member; held whether a pool sharing an up member disk with it, itself included, is
	// copying or no fill yet covers the end of its copying.
	copying, held bool
	// since is when ready last changed, calm when copying last ended, each or the pool's first step
	// under this leader.
	since, calm core.Tick
	// room is the pool's available figure before grants, gap its smallest g_d, level its water
	// level, cover the oldest fill of its disks, and total what it counts of every session, kept
	// as heartbeats change their counts.
	room, gap, level, total uint64
	cover                   core.Tick
	// gaps is g_d of each up disk holding a member, by disk, and near the indexes in pgrants of the
	// pools with a member on one of them, itself included.
	gaps    []diskGap
	near    []int
	flushes []flushAt
	figures chunkstore.Figures
	cond    chunkstore.Conditions
	// waits is whether a disk reaches its limit only with the unheard part of the grants counted.
	waits bool
}

type diskGap struct {
	disk uint32
	gap  uint64
}

func cmpGap(g diskGap, disk uint32) int { return cmp.Compare(g.disk, disk) }

type flushAt struct {
	at     core.Tick
	blocks uint64
}

// diskFill is what the leader heard of a disk: its live blocks, in all and by pool, and when on
// both clocks, and its size and log reserve in blocks from its node's report.
type diskFill struct {
	live, blocks, reserve uint64
	pools                 []chunkstore.PoolLive
	at, atRaw             core.Tick
	heard                 bool
}

// own is pool id's live blocks on the disk, never above its live blocks or its size.
func (f *diskFill) own(id core.PoolID, blocks uint64) uint64 {
	i, ok := slices.BinarySearchFunc(f.pools, id, func(p chunkstore.PoolLive, id core.PoolID) int { return cmp.Compare(p.Pool, id) })
	if !ok {
		return 0
	}
	return min(f.pools[i].Live, f.live, blocks)
}

// grantPlants are bugs a test plants: a new leader counting a session it has not heard from at
// nothing and one it has at the grant it says it holds, a lapsed session's grant dropped once
// it is fenced, grants capped by half of available only and not by the smallest gap, a shrunk
// grant counted at its new value before the session took it, grants capped and held per pool
// only, not across the pools sharing a disk, a heartbeat that holds as much as the last grant sent
// taken for one that took it, grants forgotten before an answer another leader gave, and a late
// heartbeat taken for what the daemon holds now.
type grantPlants struct {
	unheardZero, dropLapsed, noGapCap, shrinkAtOnce, perPool, echoByValue, anyAnswer, lateBeat bool
}

// Granted is the total of grants the leader counts outstanding on pool id, which its answer to a
// node's report carries for write_limit admission and recovery's room check.
func (c *Control) Granted(id core.PoolID) uint64 { return c.counted(id, 0) }

// Unheard is how many sessions the leader has not heard from about pool id, and how much of Granted
// stands for what they may hold of an earlier leader's grants, not for anything they said they hold
// or this leader gave. A primary has a write that only this part makes too much sent again, rather
// than refuse it for space. A session is heard from once a heartbeat
// of it says it took an answer of this leader lease, and is counted no more once it leaves the table.
func (c *Control) Unheard(id core.PoolID) (mounts int, blocks uint64) {
	c.each(id, func(s *SessionEntry, e *grantEntry) {
		if n := c.assumed(s, e); n > 0 {
			mounts, blocks = mounts+1, blocks+n
		}
	})
	return mounts, blocks
}

// EachUnheard calls f with each session Unheard counts about pool id, and when this leader last renewed it, 0 for never.
func (c *Control) EachUnheard(id core.PoolID, f func(s *SessionEntry, renewed core.Tick)) {
	c.each(id, func(s *SessionEntry, e *grantEntry) {
		if c.assumed(s, e) == 0 {
			return
		}
		at := core.Tick(0)
		if i, ok := slices.BinarySearchFunc(c.timers, s.ID, func(x sessTimer, id uint64) int { return cmp.Compare(x.id, id) }); ok && c.timers[i].inc != 0 {
			at = c.timers[i].at.Boot
		}
		f(s, at)
	})
}

// WritesWait reports whether pool id, as of the last Step, had room but for the unheard part of its
// grants, and some of it is left: writes that add data to a disk at its limit are sent again until those
// mounts are heard from.
func (c *Control) WritesWait(id core.PoolID) bool {
	pg := c.poolGrant(id)
	mounts, _ := c.Unheard(id)
	return pg != nil && pg.ready && pg.waits && mounts > 0
}

// Capacity is pool id's capacity figures and conditions as of the last Step, false before the
// leader has a fill of every disk holding a member of it. They leave out the unheard part of the
// pool's grants, as a primary's refusal for space does.
func (c *Control) Capacity(id core.PoolID) (*chunkstore.Figures, *chunkstore.Conditions, bool) {
	pg := c.poolGrant(id)
	if pg == nil || !pg.ready {
		return nil, nil, false
	}
	return &pg.figures, &pg.cond, true
}

// Stalls is chunkstore.Stalls of pool id in the committed table, in s's arrays, from the inputs
// the leader last placed the pool with, nil before it placed one.
func (c *Control) Stalls(id core.PoolID, now core.Tick, s *chunkstore.StallScratch) []string {
	i := slices.IndexFunc(c.pin, func(p chunkstore.PoolInputs) bool { return p.ID == id })
	j := slices.IndexFunc(c.table.Pools, func(p chunkstore.PoolTable) bool { return p.ID == id })
	if i < 0 || j < 0 {
		return nil
	}
	return s.Stalls(&c.table.Pools[j], &c.pin[i], now)
}

// Unready reports since when pool id's figures have been ready or not, and the disks they cover
// whose size this leader has not learned, appended to unsized; ok is false before its first step
// under this leader.
func (c *Control) Unready(id core.PoolID, unsized []uint32) (since core.Tick, _ []uint32, ok bool) {
	pg := c.poolGrant(id)
	if pg == nil {
		return 0, unsized, false
	}
	for _, d := range pg.figures.Disks {
		if d.Blocks == 0 {
			unsized = append(unsized, d.ID)
		}
	}
	return pg.since, unsized, true
}

// DiskGap is an up disk's g_d in a pool's grant cap and the log reserve its node reported, in blocks.
type DiskGap struct {
	Disk         uint32
	Gap, Reserve uint64
}

// Gaps appends to dst each DiskGap of pool id as of the last Step, by disk, and returns the most
// its grants may total now.
func (c *Control) Gaps(id core.PoolID, dst []DiskGap) ([]DiskGap, uint64) {
	pg := c.poolGrant(id)
	if pg == nil {
		return dst, 0
	}
	for _, g := range pg.gaps {
		dst = append(dst, DiskGap{Disk: g.disk, Gap: g.gap, Reserve: c.diskFill(g.disk).reserve})
	}
	return dst, c.limit(pg)
}

func (c *Control) poolGrant(id core.PoolID) *poolGrants {
	i, ok := slices.BinarySearchFunc(c.pgrants, id, func(p poolGrants, id core.PoolID) int { return cmp.Compare(p.id, id) })
	if !ok {
		return nil
	}
	return &c.pgrants[i]
}

// stuckPGs is pool id's Stuck PGs as of the last Step whose primary's latest report, active, has a member short.
func (c *Control) stuckPGs(id core.PoolID) []chunkstore.StuckPG {
	pg := c.poolGrant(id)
	if pg == nil {
		return nil
	}
	var out []chunkstore.StuckPG
	for _, i := range pg.cond.Stuck {
		if l := c.watch.Lead(&c.table, core.PGID{Pool: id, Index: i}); l != nil && l.Active && l.Short != 0 {
			out = append(out, chunkstore.StuckPG{PG: i, Interval: l.Interval, Short: l.Short})
		}
	}
	return out
}

func cmpGrant(e grantEntry, k grantEntry) int {
	return cmp.Or(cmp.Compare(e.session, k.session), cmp.Compare(e.pool, k.pool))
}

func (c *Control) heardFrom(session uint64) bool {
	_, ok := slices.BinarySearch(c.heard, session)
	return ok
}

// hear marks session heard from; first heard, it no longer counts writeback_buffer in a pool it
// has no entry in.
func (c *Control) hear(session uint64) {
	i, ok := slices.BinarySearch(c.heard, session)
	if ok {
		return
	}
	if si, in := slices.BinarySearchFunc(c.sess.Sessions, session, cmpSession); in && !c.stale {
		was := c.countOf(&c.sess.Sessions[si], nil)
		for j := range c.pgrants {
			q := &c.pgrants[j]
			if _, has := slices.BinarySearchFunc(c.grants, grantEntry{session: session, pool: q.id}, cmpGrant); !has {
				q.total -= was
			}
		}
	}
	c.heard = slices.Insert(c.heard, i, session)
}

// each calls f with every session of the table and its entry in pool id, nil if it has none, in
// one pass over both.
func (c *Control) each(id core.PoolID, f func(s *SessionEntry, e *grantEntry)) {
	j := 0
	for i := range c.sess.Sessions {
		s := &c.sess.Sessions[i]
		for j < len(c.grants) && cmpGrant(c.grants[j], grantEntry{session: s.ID, pool: id}) < 0 {
			j++
		}
		if j < len(c.grants) && c.grants[j].session == s.ID && c.grants[j].pool == id {
			f(s, &c.grants[j])
		} else {
			f(s, nil)
		}
	}
}

// counted is the sum, over the sessions of the table but skip, of what the leader counts each at
// in pool id: its grant's count; for one this leader has not heard from, which may hold a grant of
// an earlier leader, writeback_buffer; a fenced one until its fence is acknowledged and it leaves
// the table, since a primary may still apply its granted flushes until then.
func (c *Control) counted(id core.PoolID, skip uint64) uint64 {
	var sum uint64
	c.each(id, func(s *SessionEntry, e *grantEntry) {
		if s.ID != skip {
			sum += c.countOf(s, e)
		}
	})
	return sum
}

// countOf is what the leader counts session s at in a pool where its entry is e, nil if it has none.
func (c *Control) countOf(s *SessionEntry, e *grantEntry) uint64 {
	switch {
	case s.Fenced != 0 && c.gplant.dropLapsed:
	case e != nil:
		return e.count
	case !c.heardFrom(s.ID) && !c.gplant.unheardZero:
		return WritebackBuffer
	}
	return 0
}

// assumed is the part of countOf(s, e) that nothing s said, nor a grant of this lease, accounts for.
func (c *Control) assumed(s *SessionEntry, e *grantEntry) uint64 {
	n := c.countOf(s, e)
	switch {
	case e == nil:
		return n
	case !e.assumed:
		return 0
	}
	return n - min(n, e.most())
}

// countPools sets each pool's total from the session table, after a change to what it counts
// other than a heartbeat's own or a session first heard.
func (c *Control) countPools() {
	for i := range c.pgrants {
		c.pgrants[i].total = c.counted(c.pgrants[i].id, 0)
	}
	c.stale = false
}

// flushed is what the pool's nodes reported flushed that the fills the leader holds may not include.
func (pg *poolGrants) flushed() uint64 {
	var f uint64
	for _, x := range pg.flushes {
		f += x.blocks
	}
	return f
}

func (pg *poolGrants) flush(at core.Tick, blocks uint64) {
	if blocks == 0 {
		return
	}
	if n := len(pg.flushes); n > 0 && pg.flushes[n-1].at == at {
		pg.flushes[n-1].blocks += blocks
		return
	}
	pg.flushes = append(pg.flushes, flushAt{at, blocks})
}

// leaveTable counts in F, as of now, (1 + k) × what the leader counts each session leaving the table
// for next at: until its fence was acknowledged a primary applied its granted flushes, which the
// fills the leader holds may not include, and once gone it counts nowhere else.
func (c *Control) leaveTable(next *SessionTable) {
	for i := range c.sess.Sessions {
		s := &c.sess.Sessions[i]
		if _, in := slices.BinarySearchFunc(next.Sessions, s.ID, cmpSession); in {
			continue
		}
		for j := range c.pgrants {
			q := &c.pgrants[j]
			var e *grantEntry
			if k, ok := slices.BinarySearchFunc(c.grants, grantEntry{session: s.ID, pool: q.id}, cmpGrant); ok {
				e = &c.grants[k]
			}
			q.flush(c.now, (1+ReuseBudget)*c.countOf(s, e))
		}
	}
}

// limit is the most pg's grants may total, in blocks: half its available figure before grants
// and, so (1 + k) × Σ + F fits every disk's gap, its smallest gap over 1 + k, each less F.
func (c *Control) limit(pg *poolGrants) uint64 {
	if !pg.ready {
		return 0
	}
	f := pg.flushed()
	half := (pg.room - min(f, pg.room)) / 2
	if c.gplant.noGapCap {
		return half
	}
	return min(half, (pg.gap-min(f, pg.gap))/(1+ReuseBudget))
}

// grant answers b's pools into a at t: each flush reported since the last heartbeat counts in F
// until fills cover it; a pool the session first names is counted at writeback_buffer until it
// took an answer of this lease, and from then on at the most it can hold (grantEntry.most); a new
// grant is divided by water-filling at the last step's level, never past the room the others leave
// under the pool's limit, nor past its old value while the pool may copy or until fills cover the
// end of its copying. Only a renewed session is granted anything. latest is whether b is the last
// heartbeat its session's newest incarnation is known to have sent.
func (c *Control) grant(t core.Tick, b *SessionBeat, live, renewed, latest bool, a *SessionAnswer) {
	if c.stale {
		c.countPools()
	}
	for i := range b.Pools {
		pb := &b.Pools[i]
		g := uint64(0)
		if pg := c.poolGrant(pb.Pool); pg != nil && live {
			g = c.grantPool(t, b, pb, pg, renewed, latest)
		}
		a.Grants = append(a.Grants, PoolGrant{Pool: pb.Pool, Grant: g})
	}
	if !live || b.Issuer != c.issuer {
		// An earlier lease's late answer may still grant it space, in a pool this heartbeat does not name too.
		return
	}
	c.hear(b.Session)
	if latest {
		c.dropUnnamed(t, b)
	}
}

// dropUnnamed ends what b's session counts in each pool b does not name. A daemon names every pool it
// ever used, so its predecessor used this one, and it holds nothing there. What the predecessor
// landed counts in F until fills cover it.
func (c *Control) dropUnnamed(t core.Tick, b *SessionBeat) {
	i, _ := slices.BinarySearchFunc(c.grants, grantEntry{session: b.Session}, cmpGrant)
	for i < len(c.grants) && c.grants[i].session == b.Session {
		e := &c.grants[i]
		if slices.ContainsFunc(b.Pools, func(pb PoolBeat) bool { return pb.Pool == e.pool }) {
			i++
			continue
		}
		if pg := c.poolGrant(e.pool); pg != nil {
			pg.flush(t, (1+ReuseBudget)*e.count)
			pg.total -= e.count
		}
		c.grants = slices.Delete(c.grants, i, i+1)
	}
}

func (c *Control) grantPool(t core.Tick, b *SessionBeat, pb *PoolBeat, pg *poolGrants, renewed, latest bool) uint64 {
	k1 := uint64(1 + ReuseBudget)
	si, _ := slices.BinarySearchFunc(c.sess.Sessions, b.Session, cmpSession)
	s := &c.sess.Sessions[si]
	key := grantEntry{session: b.Session, pool: pb.Pool}
	i, ok := slices.BinarySearchFunc(c.grants, key, cmpGrant)
	var was uint64
	if ok {
		was = c.countOf(s, &c.grants[i])
	} else {
		was = c.countOf(s, nil)
		// What it may have landed in the window an earlier lease's grant opened, which no fill
		// this lease holds includes yet; and until it took an answer of this lease, an earlier
		// lease's late reply may still reach it.
		pg.flush(t, k1*pb.Held)
		key.count, key.flushed, key.assumed = WritebackBuffer, pb.Flushed, !c.gplant.unheardZero
		c.grants = slices.Insert(c.grants, i, key)
	}
	e := &c.grants[i]
	// An older heartbeat that arrives late says nothing of what the daemon holds now.
	if latest || !ok || c.gplant.lateBeat {
		if pb.Flushed >= e.flushed {
			pg.flush(t, pb.Flushed-e.flushed)
		} else {
			// A daemon that restarted without its count: what its window allowed counts until fills cover it.
			pg.flush(t, k1*e.count)
		}
		e.flushed = pb.Flushed
		e.ask, e.buffered, e.held = min(pb.Ask, WritebackBuffer), min(pb.Buffered, WritebackBuffer), pb.Held
	}
	if b.Issuer == c.issuer {
		e.assumed = false
	}
	e.took(b.Incarnation, b.Answered, c.gplant.anyAnswer)
	if c.gplant.echoByValue && pb.Held == e.grant && b.Issuer == c.issuer {
		e.sent = e.sent[:0]
	}
	g := uint64(0)
	if renewed {
		lim := c.limit(pg)
		others := pg.total - was
		g = min(e.ask, max(e.buffered, pg.level), lim-min(lim, others), c.shared(pg, others))
	}
	if pg.held {
		// A raise reaches the primaries' totals a report later and the leader's fill of a copy's
		// target trails the copies, so while copies to a disk may run, and until a fill covers
		// their end, no grant of a pool on it grows.
		g = min(g, e.grant)
	}
	if c.gplant.shrinkAtOnce {
		e.sent, e.held = e.sent[:0], 0
	}
	e.send(sentGrant{b.Incarnation, b.Request, g})
	e.grant, e.count = g, e.most()
	if e.assumed {
		e.count = max(e.count, WritebackBuffer)
	}
	pg.total = pg.total - was + c.countOf(s, e)
	return g
}

// shared is the most a grant in pg may be so that, on each of pg's disks, the grants of every pool
// with a member there keep (1 + k) × Σ + F within the smallest of their gaps, as a replica's room
// check sums every pool's grants on a disk; others is what pg counts for its other sessions.
// ponytail: first come, first served across pools; split each disk's gap between its pools if one
// pool's daemons starve another's.
func (c *Control) shared(pg *poolGrants, others uint64) uint64 {
	if len(pg.near) < 2 || c.gplant.noGapCap {
		return math.MaxUint64
	}
	out := uint64(math.MaxUint64)
	for _, d := range pg.gaps {
		gap, f, sum := d.gap, uint64(0), uint64(0)
		for _, j := range pg.near {
			q := &c.pgrants[j]
			if k, ok := slices.BinarySearchFunc(q.gaps, d.disk, cmpGap); ok {
				n := q.total
				if q.id == pg.id {
					n = others
				}
				gap, f, sum = min(gap, q.gaps[k].gap), f+q.flushed(), sum+n
			}
		}
		room := (gap - min(f, gap)) / (1 + ReuseBudget)
		out = min(out, room-min(room, sum))
	}
	return out
}

// copying counts the PGs of pool id that may still copy to an up member: each not recorded
// recovered with a member up, unless its primary's latest report, of its current interval and
// active, shows no up member lacking copies. A member down takes no copies, so a PG that cannot
// replace it holds no grant back.
func (c *Control) copying(id core.PoolID, pt *chunkstore.PoolTable) int {
	n := 0
	for i, e := range pt.PGs {
		up := uint8(0)
		for p, m := range e.Members {
			if p < 8 && m.Mark == chunkstore.MarkUp {
				up |= 1 << p
			}
		}
		if e.Recovered || up == 0 {
			continue
		}
		if l := c.watch.Lead(&c.table, core.PGID{Pool: id, Index: uint32(i)}); l == nil || !l.Active || l.Interval != e.Interval || l.Short&up != 0 {
			n++
		}
	}
	return n
}

// resetGrants forgets every grant and session heard, and readies no pool until fills after the
// next step under a lease cover what was flushed before it, a pool ready until now not ready from now.
func (c *Control) resetGrants(now core.Tick) {
	c.grants, c.heard, c.grantsFrom.set, c.stale = c.grants[:0], c.heard[:0], false, true
	for i := range c.pgrants {
		if c.pgrants[i].ready {
			c.pgrants[i].ready, c.pgrants[i].since = false, now
		}
	}
}

// fixed is what pool id counts for the sessions that ask nothing of it on this leader: those not
// heard from and the fenced.
func (c *Control) fixed(id core.PoolID) uint64 {
	var sum uint64
	c.each(id, func(s *SessionEntry, e *grantEntry) {
		switch {
		case e != nil && s.Fenced != 0 && !c.gplant.dropLapsed:
			sum += e.count
		case e == nil && !c.heardFrom(s.ID) && !c.gplant.unheardZero:
			sum += WritebackBuffer
		}
	})
	return sum
}

// level is the water level L of pool id under target: the highest at which the live sessions'
// grants min(ask, max(buffered, L)) total at most target, 0 when their floors alone exceed it.
func (c *Control) level(id core.PoolID, target uint64) uint64 {
	fill := func(l uint64) uint64 {
		var sum uint64
		c.each(id, func(s *SessionEntry, e *grantEntry) {
			if e != nil && s.Fenced == 0 {
				sum += min(e.ask, max(e.buffered, l))
			}
		})
		return sum
	}
	lo, hi := uint64(0), WritebackBuffer
	if fill(hi) <= target {
		return hi
	}
	for lo < hi {
		mid := hi - (hi-lo)/2
		if fill(mid) <= target {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return lo
}

// fill takes a disk heartbeat's fills at t.
func (c *Control) fill(t lease.Time, rp *chunkstore.Report) {
	for _, s := range rp.Disks {
		if id := c.diskOfLog(s.Log); id != 0 {
			f := c.diskFill(id)
			f.live, f.pools, f.at, f.atRaw, f.heard = s.Fill, append(f.pools[:0], s.Pools...), t.Boot, t.Raw, true
		}
	}
}

// AppendDisks appends to dst every recorded disk not gone, as Step takes its disks: at the size, log
// reserve and fill its node last reported, or at size 0 until it reports.
func (c *Control) AppendDisks(dst []chunkstore.Disk) []chunkstore.Disk {
	for _, d := range c.rec.Disks() {
		if !d.Gone {
			f := c.diskFill(d.ID)
			dst = append(dst, chunkstore.Disk{ID: d.ID, Blocks: f.blocks, Reserve: f.reserve, Live: f.live})
		}
	}
	return dst
}

// FillFresh is how recently, on both its clocks, the leader must have heard a disk's fill to pass
// it on in its answer to a node's report: two of the disk's heartbeats.
const FillFresh = core.Tick(2_000_000)

// Membership sets m to the leader's answer to a node's report at t: each committed disk not gone
// that at gives a loop, with the size and log reserve its node last reported and the fill its
// heartbeat gave within FillFresh, each committed pool's grants outstanding and write_limit as of
// the committed table's epoch, once a step set them, the committed shard map and format level.
func (c *Control) Membership(t lease.Time, m *Membership, at func(d *DiskEntry) (core.NodeID, bool)) {
	m.Disks, m.Grants, m.Epoch = m.Disks[:0], m.Grants[:0], 0
	if len(c.pgrants) > 0 {
		m.Epoch = c.table.Epoch
	}
	for i := range c.disks {
		d := &c.disks[i]
		loop, ok := at(d)
		if d.Gone || !ok {
			continue
		}
		f := c.diskFill(d.ID)
		fresh := f.heard && t.Boot-min(f.at, t.Boot) < FillFresh && t.Raw-min(f.atRaw, t.Raw) < FillFresh
		m.Disks = append(m.Disks, DiskAddr{Disk: d.ID, Log: d.Log, At: loop, Blocks: f.blocks, Reserve: f.reserve, Live: f.live, Filled: fresh})
	}
	for _, pg := range c.pgrants {
		_, unheard := c.Unheard(pg.id)
		m.Grants = append(m.Grants, PoolGrant{Pool: pg.id, Grant: c.Granted(pg.id), WriteLimit: pg.writeLimit, Available: pg.figures.Available, Unheard: unheard})
	}
	// ponytail: every entry in every answer, as a restarted node needs the settings of each group
	// its disks may hold before they recover; an answer past core.MaxMsgData is not sent, so send
	// a node only its own groups past a start once maps grow to thousands of groups.
	m.MapV, m.Plans, m.Acked, m.Format = c.smapV, c.smap.Groups, c.sess.Acked, c.format
	m.Maint = c.Maintained(m.Maint[:0])
}

func (c *Control) diskOfLog(log uint64) uint32 {
	for _, d := range c.rec.Disks() {
		if d.Log == log && !d.Gone {
			return d.ID
		}
	}
	return 0
}

func (c *Control) diskFill(id uint32) *diskFill {
	for int(id) > len(c.fills) {
		c.fills = append(c.fills, diskFill{})
	}
	return &c.fills[id-1]
}

// grantStep sets each committed pool's room for grants and water level at now from the fills and
// asks heard, with its capacity figures and conditions over ds and the committed table; moved lists the pools whose
// table this step changes. A pool is ready once every up disk holding a member of it reported its
// size and a fill at least FillCover after this leader's first step under its lease, when no
// earlier leader answers any more, so its fills include every flush an earlier leader heard. It
// drops the flushes every such disk's fill covers, and the state of sessions that left the table.
func (c *Control) grantStep(now core.Tick, leased bool, ds []chunkstore.Disk, moved []core.PoolID) {
	if !c.grantsFrom.set && leased {
		c.grantsFrom.set, c.grantsFrom.at = true, now
	}
	in := func(id uint64) bool {
		_, ok := slices.BinarySearchFunc(c.sess.Sessions, id, cmpSession)
		return ok
	}
	c.grants = slices.DeleteFunc(c.grants, func(e grantEntry) bool { return !in(e.session) })
	c.heard = slices.DeleteFunc(c.heard, func(id uint64) bool { return !in(id) })
	var next []poolGrants
	for _, cp := range c.pools {
		pg := poolGrants{id: cp.ID, since: now, calm: now}
		old := c.poolGrant(cp.ID)
		if old != nil {
			pg = *old
		}
		j, ok := c.tablePool(cp.ID)
		if !ok {
			continue
		}
		pt := &c.table.Pools[j]
		disks := c.poolInputs(cp, ds).Disks
		for k := range disks {
			disks[k].Slots = 0
		}
		for _, e := range pt.PGs {
			for _, m := range e.Members {
				if k := slices.IndexFunc(disks, func(d chunkstore.Disk) bool { return d.ID == m.Disk }); k >= 0 {
					disks[k].Slots++
				}
			}
		}
		ready, cover, gap := true, core.Tick(math.MaxUint64), uint64(math.MaxUint64)
		pg.gaps = pg.gaps[:0]
		for k := range disks {
			d := &disks[k]
			f := c.diskFill(d.ID)
			if f.blocks != 0 {
				d.Blocks = f.blocks
			}
			if f.heard {
				d.Live = f.live
			}
			d.Own = f.own(cp.ID, d.Blocks)
			if d.Slots == 0 || d.Mark != chunkstore.MarkUp {
				continue
			}
			if !c.grantsFrom.set || !f.heard || f.blocks == 0 || f.at < c.grantsFrom.at+FillCover {
				ready = false
				continue
			}
			cover = min(cover, f.at)
		}
		all := c.counted(cp.ID, 0)
		_, unheard := c.Unheard(cp.ID)
		pg.figures = cp.Pool.Capacity(disks, all-unheard, now)
		for _, df := range pg.figures.Disks {
			if f := c.diskFill(df.ID); slices.ContainsFunc(disks, func(d chunkstore.Disk) bool { return d.ID == df.ID && d.Mark == chunkstore.MarkUp }) {
				// Recovery's room check keeps a chunk for the copy it starts, so within a chunk of
				// write_limit the grants leave that chunk too, or a refill stops there for as long
				// as daemons ask.
				g := df.Blocks - min(max(df.Live+core.BlocksPerChunk, df.Limit)+f.reserve, df.Blocks)
				gap = min(gap, g)
				pg.gaps = append(pg.gaps, diskGap{df.ID, g})
			}
		}
		slices.SortFunc(pg.gaps, func(a, b diskGap) int { return cmp.Compare(a.disk, b.disk) })
		pg.ready, pg.room, pg.gap, pg.cover = ready && gap != math.MaxUint64, pg.figures.Ungranted, gap, cover
		pg.writeLimit = cp.Pool.WriteLimit
		if old != nil && old.ready != pg.ready {
			pg.since = now
		}
		if pg.ready {
			pg.flushes = slices.DeleteFunc(pg.flushes, func(x flushAt) bool { return cover >= x.at+FillCover })
		}
		pgs := c.copying(cp.ID, pt)
		pg.cond.Update(&pg.figures, !slices.Contains(moved, cp.ID) && pt.Recovered(), pgs)
		pg.waits = false
		if unheard > 0 && !pg.cond.Full {
			whole := cp.Pool.Capacity(disks, all, now)
			pg.waits = slices.ContainsFunc(whole.Disks, func(d chunkstore.DiskFigures) bool { return d.Blocks != 0 && d.Full() })
		}
		c.watch.Watch(now, pt, &pg.cond)
		copying := slices.Contains(moved, cp.ID) || pgs > 0
		if pg.copying && !copying {
			pg.calm = now
		}
		pg.copying = copying
		next = append(next, pg)
	}
	for i := range next {
		pg := &next[i]
		pg.near, pg.held = pg.near[:0], false
		for j := range next {
			q := &next[j]
			if j == i || !c.gplant.perPool && slices.ContainsFunc(q.gaps, func(g diskGap) bool {
				_, ok := slices.BinarySearchFunc(pg.gaps, g.disk, cmpGap)
				return ok
			}) {
				pg.near = append(pg.near, j)
				pg.held = pg.held || q.copying || q.cover < q.calm+FillCover
			}
		}
	}
	c.pgrants = next
	c.countPools()
	for i := range c.pgrants {
		// Under the disk cap the other pools on its disks leave it, so its sessions divide
		// that max-min, rather than the first to ask taking it whole.
		pg := &c.pgrants[i]
		target := min(c.limit(pg), c.shared(pg, 0))
		pg.level = c.level(pg.id, target-min(target, c.fixed(pg.id)))
	}
	c.watch.Forget(&c.table)
}
