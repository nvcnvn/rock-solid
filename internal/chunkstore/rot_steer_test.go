package chunkstore

import (
	"bytes"
	"errors"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// inject now and then, a calm of up to a second after the last, makes a few blocks of a live extent on a random serving
// disk stay bad until written: one time in two a member's newest extent, often its log's tail, and one time in four of
// those its record's header, which only a restart reads. One time in 8, or in 2 while a member is out of the PG, the
// block goes bad on every other serving member too, or on all but one. One time in 4, and after each header, the nodes
// restart (restart), at once or within half a second, once later records may make theirs a lost record, not one in
// doubt. The steering is #309's: without it the run never reached a write lost on every copy, nor 6 of chunkstore's 12
// plants. On slot disks the run keeps its unsteered draws: steered, its seed 0 fails a recovery on a bad block 1 of a
// segment read in full (#313).
func (rr *rotRun) inject() {
	if rr == nil {
		return
	}
	if rr.header != nil {
		rr.loseHeader()
		return
	}
	if rr.crashes != nil && rr.r.c.s.Time() >= rr.crashAt {
		rr.restart(rr.crashes)
		rr.crashes = nil
	}
	if rr.answers {
		if rr.r.c.s.Time() < rr.deaf {
			rr.r.a.unheard(rr.r.c)
		}
		rr.restartAnswered()
		return
	}
	rr.tearUnsent()
	rr.rotDecision()
	if len(rr.regions) >= maxRotRegions || rr.r.c.s.Time() < rr.calm || !rr.rng.Chance(1, 250) {
		return
	}
	c := rr.r.c
	n := int(rr.rng.Below(uint64(len(c.reps))))
	if !c.s.Node(uint32(n)).Up() || !c.reps[n].Store().Serving() {
		return
	}
	ch := rr.r.chunks[rr.rng.Below(2)]
	b := rr.rng.Below(2 * faultSpan / core.BlockSize)
	if rr.slots && rr.rng.Chance(1, 2) {
		b = rr.rng.Below(core.BlocksPerChunk)
	}
	e, ok := c.reps[n].Store().Index().Lookup(testPool, ch, uint16(b))
	if !rr.slots && rr.rng.Chance(1, 2) {
		ch, e, ok = rr.newest(n)
		b = uint64(e.First)
	}
	if !ok || e.LBA == 0 {
		return
	}
	if !rr.slots {
		rr.calm = c.s.Time() + core.Tick(rr.rng.Below(1_000_000))
	}
	effect := []sim.FaultEffect{sim.FailIO, sim.DamageRead}[rr.rng.Below(2)]
	first, last := badRegion(rr.rng, e)
	header := !rr.slots && e.Header != 0 && rr.rng.Chance(1, 4)
	if header {
		first, last, effect = e.Header, e.Header, sim.DamageRead
		rr.spoil(n, e.Header)
	}
	c.s.Node(uint32(n)).Disk(0).StickyBad(first, last, effect)
	c.tape.Record(ch.Hash(), 0, n, "disk %d's block %d of %v at %s goes bad, LBAs %d to %d (header %v): %v", c.ids[n], b, ch, ver(e.Version), first, last, header, effect)
	c.noteRot(n, ch, b, e.Version)
	rr.regions = append(rr.regions, rotRegion{n, first, last, effect, ch, e.Version, rr.recordOf(n, e.Header), c.ids[n]})
	rotted, serving := []int{n}, rr.serving()
	if rr.rng.Chance(1, 8) || !rr.slots && len(serving) < len(rr.r.members()) && rr.rng.Chance(1, 2) {
		spared := -1
		if !rr.slots && len(serving) > 0 && rr.rng.Chance(1, 2) {
			spared = serving[rr.rng.Below(uint64(len(serving)))]
		}
		for _, o := range serving {
			if e, ok := c.reps[o].Store().Index().Lookup(testPool, ch, uint16(b)); o != n && o != spared && ok && e.LBA != 0 {
				at := e.BlockLBA(uint16(b))
				c.s.Node(uint32(o)).Disk(0).StickyBad(at, at, effect)
				c.tape.Record(ch.Hash(), 0, o, "disk %d's block %d of %v at %s goes bad too, LBA %d: %v", c.ids[o], b, ch, ver(e.Version), at, effect)
				c.noteRot(o, ch, b, e.Version)
				rr.regions = append(rr.regions, rotRegion{o, at, at, effect, ch, e.Version, rr.recordOf(o, e.Header), c.ids[o]})
				rotted = append(rotted, o)
			}
		}
	}
	if !rr.slots && rr.crashes == nil && (header || rr.rng.Chance(1, 4)) {
		rr.crashes, rr.crashAt = rotted, c.s.Time()
		if rr.rng.Chance(1, 2) {
			rr.crashAt += core.Tick(rr.rng.Below(500_000))
		}
	}
}

// maxAnswered bounds the restarts of restartAnswered in a run.
const maxAnswered = 6

// restartAnswered rots the header of a newer record of a member of PG 0's interval and restarts its node at once: one
// time in two as the newest answer an undecided peering holds is its, so the interval's list is made of what it no
// longer holds; and now and then once the interval is active, with the clients quiet from 20 ms before until the interval
// ends but for one to three writes once the member serves again, which reach it in the interval it restarted in. The
// leader hears no ask for up to four seconds from the restart. One node of a run is struck, so another copy of each
// write is left.
func (rr *rotRun) restartAnswered() {
	c := rr.r.c
	now := c.s.Time()
	if rr.quiet && rr.struck != 0 {
		_, e := c.table.entry(rr.r.pg())
		n := rr.regions[0].node
		switch {
		case e.Interval != rr.struck || now >= rr.deaf+2_000_000:
			rr.quiet, rr.struck, rr.allowed, rr.granted = false, 0, 0, false
		case !rr.granted && c.reps[n] != rr.old && c.s.Node(uint32(n)).Up() && c.reps[n].Store().Serving():
			rr.allowed, rr.granted = 1+int(rr.rng.Below(3)), true
		}
		return
	}
	if rr.answered >= maxAnswered || now < rr.deaf || now < rr.strikeAt {
		return
	}
	for d, r := range c.reps {
		if r == nil || !c.s.Node(uint32(d)).Up() {
			continue
		}
		i := r.lead(rr.r.pg())
		if i < 0 {
			continue
		}
		_, e := r.table.entry(rr.r.pg())
		l := &r.leads[i]
		var disk uint32
		switch {
		case l.active && rr.quiet:
			disk = rr.strike
		case l.active && rr.r.busy() && rr.rng.Chance(1, 100):
			rr.quiet, rr.strikeAt, rr.strike = true, now+20_000, e.Members[rr.rng.Below(uint64(len(e.Members)))].Disk
			return
		case !l.active && l.peer != nil && !l.peer.decided && len(l.peer.replies) > 0 && rr.rng.Chance(1, 2):
			disk = l.peer.replies[len(l.peer.replies)-1].disk
		default:
			continue
		}
		n := c.node(disk)
		if n < 0 || n == d || !upIn(e, disk, e.Interval) || !c.s.Node(uint32(n)).Up() || c.reformat[n] || !c.reps[n].Store().Serving() {
			continue
		}
		ch, x, ok := rr.overtaken(n)
		if !ok || x.Header == 0 || len(rr.regions) > 0 && rr.regions[0].node != n {
			continue
		}
		rr.answered++
		rr.spoil(n, x.Header)
		disklogtest.RotHeader(c.s.Node(uint32(n)).Disk(0), x.Header, 24, 0x10)
		c.tape.Record(ch.Hash(), 0, n, "disk %d's header of %v at %s goes bad after it answered interval %d's peering, LBA %d", disk, ch, ver(x.Version), e.Interval, x.Header)
		c.noteRot(n, ch, uint64(x.First), x.Version)
		rr.regions = append(rr.regions, rotRegion{n, x.Header, x.Header, sim.DamageRead, ch, x.Version, rr.recordOf(n, x.Header), disk})
		c.s.CrashRandom(uint32(n))
		rr.deaf = now + core.Tick(rr.rng.Below(4_000_000))
		if rr.quiet {
			rr.struck, rr.old = e.Interval, c.reps[n]
		}
		return
	}
	rr.quiet = false
}

// unheard reports whether restartAnswered struck node n and the leader may not have heard its ask since: a removal it
// commits before then leaves the copies that rot right after any removal would (ci-rot-moves-heard).
func (rr *rotRun) unheard(n int) bool {
	return rr != nil && rr.answers && len(rr.regions) > 0 && rr.regions[0].node == n && rr.r.c.s.Time() < rr.deaf+RetryAfter
}

// quieted reports whether the clients may start no write now.
func (rr *rotRun) quieted() bool { return rr != nil && rr.quiet && rr.allowed <= 0 }

// overtaken is a newest extent of one of PG 0's chunks on node n, or, both being of its last 2 ms of writes, its newest
// extent but those: a later record in the log proves its record durable, so recovery reports it lost where it would drop
// the log's last as torn.
func (rr *rotRun) overtaken(n int) (core.ChunkID, Extent, bool) {
	ch, last, ok := rr.newest(n)
	if !ok {
		return ch, last, false
	}
	end := rr.ordered[ChunkVersion{ch, last.Version}] - 2_000
	for _, o := range rr.r.chunks {
		if _, x, ok := rr.newestOf(n, ^core.Tick(0), o); o != ch && ok && rr.ordered[ChunkVersion{o, x.Version}] <= end {
			return o, x, true
		}
	}
	return rr.newestOf(n, end, rr.r.chunks[:]...)
}

// newest is node n's newest extent of PG 0's chunks, by when a primary first ordered its version: its last write, often
// the record at its log's tail, which a restart then holds in doubt.
func (rr *rotRun) newest(n int) (core.ChunkID, Extent, bool) {
	return rr.newestOf(n, ^core.Tick(0), rr.r.chunks[:]...)
}

// newestOf is newest among the extents of chunks whose version was first ordered by end.
func (rr *rotRun) newestOf(n int, end core.Tick, chunks ...core.ChunkID) (core.ChunkID, Extent, bool) {
	var ch core.ChunkID
	var got Extent
	var at core.Tick
	for _, c := range chunks {
		for _, e := range rr.r.c.reps[n].Store().ix.overlapping(nil, testPool, c, 0, 0, int(rr.r.span/core.BlockSize)) {
			if t := rr.ordered[ChunkVersion{c, e.Version}]; e.LBA != 0 && t <= end && (got.LBA == 0 || t > at || t == at && c == ch && e.Version > got.Version) {
				ch, got, at = c, e, t
			}
		}
	}
	return ch, got, got.LBA != 0
}

// restart crashes the nodes whose copies just went bad, so they recover with the bad blocks in their logs. One time in
// two another member of the PG, every member running, goes down with them for a few heartbeats, the authority marking
// it down unless it is the primary, so the PG peers without its whole copy.
func (rr *rotRun) restart(ns []int) {
	r, c := rr.r, rr.r.c
	ms := r.members()
	all := !slices.ContainsFunc(ms, func(m Member) bool { return !r.running(m) })
	for _, n := range ns {
		if !c.reformat[n] && c.s.Node(uint32(n)).Up() {
			c.s.CrashRandom(uint32(n))
		}
	}
	whole := slices.DeleteFunc(slices.Clone(ms), func(m Member) bool { return slices.Contains(ns, c.node(m.Disk)) })
	if !all || len(whole) == 0 || !rr.rng.Chance(1, 2) {
		return
	}
	m := whole[rr.rng.Below(uint64(len(whole)))]
	if n := c.node(m.Disk); !c.reformat[n] {
		c.s.CrashFor(uint32(n), core.Tick(1+rr.rng.Below(5))*sim.Heartbeat)
	}
	if m.Disk != ms[0].Disk {
		r.a.down[m.Disk], r.tainted[m.Disk] = c.s.Time(), true
		r.publish()
	}
}

// tail, in one run in two, makes the clients' last write bad once they have ended, past maxRotRegions: a block of
// its version, or one time in four its record's header, on every member serving that holds it, or on all but one,
// and restarts them, so the PG peers holding the version in doubt or lost on every copy, the one loss of an
// acknowledged write the design accepts, or with the spared copy down and not reached.
func (rr *rotRun) tail() {
	rr.endCut()
	if rr == nil || rr.slots || rr.answers || !rr.rng.Chance(1, 2) {
		return
	}
	c, serving := rr.r.c, rr.serving()
	if len(serving) == 0 {
		return
	}
	ch, e, ok := rr.newest(serving[0])
	if !ok {
		return
	}
	spared := -1
	if rr.rng.Chance(1, 2) {
		spared = serving[rr.rng.Below(uint64(len(serving)))]
	}
	header := rr.rng.Chance(1, 4)
	var rotted []int
	for _, n := range serving {
		x, ok := c.reps[n].Store().Index().Lookup(testPool, ch, e.First)
		if n == spared || !ok || x.LBA == 0 || x.Version != e.Version {
			continue
		}
		at, effect := x.BlockLBA(e.First), []sim.FaultEffect{sim.FailIO, sim.DamageRead}[rr.rng.Below(2)]
		if header && x.Header != 0 {
			at, effect = x.Header, sim.DamageRead
			rr.spoil(n, x.Header)
		}
		c.s.Node(uint32(n)).Disk(0).StickyBad(at, at, effect)
		c.tape.Record(ch.Hash(), 0, n, "disk %d's block %d of %v at %s goes bad after the writes, LBA %d (header %v): %v", c.ids[n], e.First, ch, ver(x.Version), at, header, effect)
		c.noteRot(n, ch, uint64(e.First), x.Version)
		rr.regions = append(rr.regions, rotRegion{n, at, at, effect, ch, x.Version, rr.recordOf(n, x.Header), c.ids[n]})
		rotted = append(rotted, n)
	}
	if len(rotted) > 0 {
		rr.restart(rotted)
	}
}

// wholeNow is what each serving disk's store holds whole of PG 0's chunks now, a version bad on a block or not, mapped or,
// after a restart, gated until a decision.
func (rr *rotRun) wholeNow() map[uint32][]ChunkVersion {
	c, h := rr.r.c, map[uint32][]ChunkVersion{}
	for n, rep := range c.reps {
		if !c.s.Node(uint32(n)).Up() || !rep.Store().Serving() {
			continue
		}
		d := c.ids[n]
		h[d] = []ChunkVersion{}
		for _, ch := range rr.r.chunks {
			x, _ := rep.Store().Index().Chunk(testPool, ch)
			h[d] = append(h[d], ChunkVersion{ch, max(x.Whole, rep.Store().Settled(testPool, ch))})
		}
	}
	return h
}

// lostBefore reports whether a peering of an interval after v's and before last, decided and then overtaken by a table
// before it activated, already found version v of ch lost on every copy by the run's rot (rotted): members may settle
// that decision and so forget their doubt before the next peering asks. As it widens what the check excuses, no word of
// a member is enough: each disk that was up in an interval from v's to that peering's was serving as it decided, and
// held no copy of v whole but one the run made bad.
func (rr *rotRun) lostBefore(ch core.ChunkID, v uint64, last uint32) bool {
	for k := intervalOf(v) + 1; k < last; k++ {
		if rr.rotted(ch, v, k) && !rr.peers[k].copyLeft(ch, v, k, rr.regions) {
			return true
		}
	}
	return false
}

// copyLeft reports whether a disk up in an interval from v's to k held v whole as the peering of k decided, the run
// not having made it bad there, or was not serving, so nothing says it did not.
func (p peerView) copyLeft(ch core.ChunkID, v uint64, k uint32, bad []rotRegion) bool {
	for i := intervalOf(v); i <= k; i++ {
		for _, m := range membersIn(&p.e, i) {
			held, serving := p.held[m.Disk]
			if m.Mark != MarkUp || serving && !slices.ContainsFunc(held, func(x ChunkVersion) bool { return x.Chunk == ch && x.Version >= v }) {
				continue
			}
			if !serving || !slices.ContainsFunc(bad, func(g rotRegion) bool { return g.disk == m.Disk && g.chunk == ch && g.version == v }) {
				return true
			}
		}
	}
	return false
}

// forLost reports whether the peering kept v of ch for a disk up in v's interval that answered lost: no other reply holds
// v or a later version whole and one holds v in doubt, but the lost one, which can prove neither, may hold v acknowledged. Or
// another reply only lists v, that disk's own copy gone, unproven since a lost record or never recovered, and the lost one,
// which it was to be recovered from, holds v or a later version in doubt.
// A reply of a disk up in v's interval that holds none of v proves no client heard OK for it, so nothing is kept for the lost one,
// unless a decision fixed v since, which a reply that lists it says: a client may have read it.
func (p peerView) forLost(ch core.ChunkID, v uint64) bool {
	doubt, listed, unproven, disproved, lost, lostDoubt := false, false, false, false, false, false
	for i := range p.replies {
		r := &p.replies[i]
		if r.lost {
			lost = lost || upIn(&p.e, r.disk, intervalOf(v))
			lostDoubt = lostDoubt || slices.ContainsFunc(r.chunks, func(c ChunkPeer) bool { return c.Chunk == ch && c.Doubt >= v })
			continue
		}
		holds := false
		for _, c := range r.chunks {
			if c.Chunk != ch {
				continue
			}
			if c.Whole >= v {
				if !c.Listed || c.Kept < v {
					return false
				}
				unproven = true
			}
			doubt, listed = doubt || c.Doubt == v, listed || c.Listed && c.Kept == v
			holds = c.Doubt >= v || c.Listed && c.Kept >= v
		}
		disproved = disproved || !holds && upIn(&p.e, r.disk, intervalOf(v))
	}
	return lost && doubt && !unproven && !disproved || listed && lostDoubt
}

// claim is the acknowledged version of ch that property 19 claims a source of when interval k activates keeping kept
// of ch unfound, given a, the newest acknowledged, or 0 for none: none once a member maps a block of ch bad with no
// good copy (gone), else the newest acknowledged version the run has not judged lost (lostAt). It claims none for
// a version the decision keeps that no reply of a peering since its interval held whole on a copy the run left good: a
// whole copy a crash left in doubt beside rotted ones leaves ch unfound, and unfound it stays, as does one whose whole
// copies all went bad. Nor does it where a peering kept the version for a lost member (forLost)
// while a disk its table names held the acknowledged one whole, for a give-up to bring back.
func (rr *rotRun) claim(ch core.ChunkID, a, kept uint64, k uint32) uint64 {
	if rr == nil {
		return a
	}
	if rr.gone(ch) {
		return 0
	}
	if x := rr.r.c.hist; x != nil {
		a = 0
		for id, op := range rr.r.ops {
			if rp, ok := rr.r.c.cl.replies[id]; ok && rp.Status == StatusOK && op.c == ch && rp.Version > a {
				if i, ok := x.byID[id]; !ok || x.ops[i].lostAt == 0 {
					a = rp.Version
				}
			}
		}
	}
	for i := intervalOf(kept); kept > a && i <= k; i++ {
		if p, ok := rr.peers[i]; ok && p.forLost(ch, kept) && (a == 0 || p.copyLeft(ch, a, i, nil)) {
			return 0
		}
	}
	for i := intervalOf(a) + 1; a != 0 && kept >= a && i <= k; i++ {
		if p, ok := rr.peers[i]; ok && len(p.replies) > 0 && !slices.ContainsFunc(p.replies, func(rp peerReply) bool {
			j := slices.IndexFunc(rp.chunks, func(c ChunkPeer) bool { return c.Chunk == ch })
			return j >= 0 && !rp.chunks[j].Listed && rp.chunks[j].Whole >= a && (rp.chunks[j].Whole > a || !slices.ContainsFunc(rr.regions, func(g rotRegion) bool {
				return g.node == rr.r.c.node(rp.disk) && g.chunk == ch && g.version == a
			}))
		}) {
			return 0
		}
	}
	return a
}

// The rot run's steering reaches its rare paths: a seed of it loses an acknowledged write on every copy, the one loss
// the design accepts, which no seed of thousands reached before the run was steered (#309). About 10 seeds in 100 do.
func TestTheRotRunLosesAWriteOnEveryCopyInSomeSeeds(t *testing.T) {
	t.Parallel()
	if !seeds.Catch(t, nil, 71, seeds.For(15, 300), func(seed uint64) (bool, error) {
		r, err := runPrimaryRunOn(t, seed, nil, false, 2, false, false, true, &rotRun{rng: core.NewRand(seed ^ 0x707)})
		if err != nil {
			return false, err
		}
		return slices.ContainsFunc(r.c.hist.ops, func(o histOp) bool { return o.lostAt != 0 }), nil
	}) {
		t.Fatal("no seed of the rot run lost a write on every copy")
	}
}

// unverified reports whether node n maps a block of ch in the run's span on a record whose header the run made bad: the
// store checks a read against that header and accepts a member's copy only at the same version, which no member may
// map, so no read of the chunk there answers (#322).
func (rr *rotRun) unverified(n int, ch core.ChunkID) bool {
	if rr == nil {
		return false
	}
	disk := rr.r.c.s.Node(uint32(n)).Disk(0)
	return slices.ContainsFunc(rr.r.c.reps[n].Store().ix.overlapping(nil, testPool, ch, 0, 0, int(rr.r.span/core.BlockSize)), func(e Extent) bool {
		return e.LBA != 0 && e.Header != 0 && disk.StickyBadLeft(e.Header, e.Header) > 0
	})
}

// spoil damages the parity of the record header on node n about to go bad, which would set the damage right, for three headers in four
// that end in their first sector: of a longer one two damaged sectors read as torn (docs/design/disk-recovery.md, "Rot or a torn write").
func (rr *rotRun) spoil(n int, header core.LBA) {
	d, st := rr.r.c.s.Node(uint32(n)).Disk(0), rr.r.c.reps[n].Store()
	if h, ok := headerOn(d, st, header); ok && h.Layout.HeaderBytes <= sim.SectorSize && header%4 != 0 {
		disklogtest.SpoilParity(d, header)
	}
}

// headerRotted reports whether node n maps block b of ch under a record header the run made bad, which the store checks
// a read of it against, so it answers unfound but now and then and serves no repair (#322).
func (rr *rotRun) headerRotted(n int, ch core.ChunkID, b uint16) bool {
	e, _ := rr.r.c.reps[n].Store().Index().Lookup(testPool, ch, b)
	return e.Header != 0 && rr.r.c.s.Node(uint32(n)).Disk(0).StickyBadLeft(e.Header, e.Header) > 0
}

// errLostWitness ends a rot run that stuck tells apart: a planted error no check reports.
var errLostWitness = errors.New("held off #324")

// stuck reports whether a PG's lead peers undecided for want of a witness of a past interval that could have taken
// writes, every member up in it answering lost or formatted again: the lost member ends its lostness only at the next
// decision, and a disk formatted again, as rot has the run do to one the design fails, never answers, so peering never decides (#324). It then lets the run go on as a
// planted one whose only finding is errLostWitness.
func (rr *rotRun) stuck() bool {
	if rr == nil {
		return false
	}
	c := rr.r.c
	for n, rep := range c.reps {
		if !c.s.Node(uint32(n)).Up() {
			continue
		}
		for i := range rep.leads {
			l := &rep.leads[i]
			if _, e := rep.table.entry(l.pg); e != nil && l.peer != nil && !l.peer.decided && lacksWitness(e, l.peer.replies, c.ids) {
				c.planted, c.found = true, errLostWitness
				return true
			}
		}
	}
	return false
}

func lacksWitness(e *PGEntry, replies []peerReply, ids []uint32) bool {
	lost := func(m Member) bool {
		return m.Mark == MarkUp && slices.ContainsFunc(replies, func(rp peerReply) bool { return rp.disk == m.Disk && rp.lost })
	}
	return slices.ContainsFunc(e.Past, func(past PastInterval) bool {
		x := PGEntry{Members: past.Members}
		_, up := x.primary()
		return up && x.live() >= int(past.MinLive) && !slices.ContainsFunc(past.Members, func(m Member) bool {
			return m.Mark == MarkUp && slices.Contains(ids, m.Disk) && !lost(m)
		})
	})
}

// The last activated interval was live on disks 2 and 3: while one of them runs and answers, or may yet, the peering is not stuck.
func TestAPeeringLacksAWitnessOnceNoDiskOfAnIntervalCanAnswer(t *testing.T) {
	t.Parallel()
	in := []Member{{Disk: 2}, {Disk: 3}, {Disk: 1, Mark: MarkDown}}
	e := &PGEntry{Interval: 4, Activated: 3, Members: in, Past: []PastInterval{{Interval: 3, MinLive: 2, Members: in}}}
	lost := func(d uint32) peerReply { return peerReply{disk: d, lost: true} }
	for name, tc := range map[string]struct {
		replies []peerReply
		ids     []uint32
		want    bool
	}{
		"both run":                                 {nil, []uint32{1, 2, 3}, false},
		"one lost, the other yet to answer":        {[]peerReply{lost(2)}, []uint32{1, 2, 3}, false},
		"both lost":                                {[]peerReply{lost(2), lost(3)}, []uint32{1, 2, 3}, true},
		"one lost, the other formatted again":      {[]peerReply{lost(2)}, []uint32{1, 2, 5}, true},
		"both formatted again":                     {nil, []uint32{1, 4, 5}, true},
		"one formatted again, the other to answer": {nil, []uint32{1, 4, 3}, false},
	} {
		if got := lacksWitness(e, tc.replies, tc.ids); got != tc.want {
			t.Errorf("%s: lacks a witness %v, want %v", name, got, tc.want)
		}
	}
}

// held is err, but none once stuck held the run off.
func (rr *rotRun) held(found, err error) error {
	if errors.Is(found, errLostWitness) {
		return nil
	}
	return err
}

// headerOn is the record header at lba of st's log on d, if it decodes.
func headerOn(d *sim.Disk, st *Store, lba core.LBA) (disklog.RecordHeader, bool) {
	seg, at := uint32(uint64(lba)/uint64(st.sb.SegmentBlocks)), uint32(uint64(lba)%uint64(st.sb.SegmentBlocks))
	sh, err := disklog.DecodeSegmentHeader(d.Read(st.sb.LBA(seg, 0), 1))
	if err != nil {
		return disklog.RecordHeader{}, false
	}
	left := st.sb.SegmentBlocks - at
	h, err := disklog.DecodeHeader(d.Read(lba, uint64(left)), disklog.Place{LogID: st.sb.LogID, Seq: sh.Seq, Offset: at}, left, nil)
	return h, err == nil
}

// recordOf is the chunk versions node n logged or maps in the record whose header is at header: a later write in the
// same record can supersede a version's blocks, leaving it unmapped but in the record.
func (rr *rotRun) recordOf(n int, header core.LBA) []ChunkVersion {
	var with []ChunkVersion
	if header != 0 {
		st, d := rr.r.c.reps[n].Store(), rr.r.c.s.Node(uint32(n)).Disk(0)
		h, _ := headerOn(d, st, header)
		for _, e := range h.Entries {
			if (e.HasBlocks() || e.Kind == disklog.EntrySlot || e.Kind == disklog.EntryPunch) && e.Version != 0 && !slices.Contains(with, ChunkVersion{e.Chunk, e.Version}) {
				with = append(with, ChunkVersion{e.Chunk, e.Version})
			}
		}
	}
	for _, ch := range rr.r.chunks {
		for _, e := range rr.r.c.reps[n].Store().ix.overlapping(nil, testPool, ch, 0, 0, int(rr.r.span/core.BlockSize)) {
			if header != 0 && e.Header == header && !slices.Contains(with, ChunkVersion{ch, e.Version}) {
				with = append(with, ChunkVersion{ch, e.Version})
			}
		}
	}
	return with
}

// Regression (#335, seed 8001197 of the rot run): rep2, both disks stalled. X goes out; Y, then Z a millisecond later,
// both of X's block, queue behind X's round and share the next record on each member, Z's block superseding Y's; all
// three are acknowledged. The run rots that record's block, Z's, on both members, and both restart: replay drops the
// record in doubt, and the decision keeps X. Y is lost on every copy by the run's own rot on its record, and is excused.
func TestRotOnARecordExcusesAVersionItsLaterWriteSuperseded(t *testing.T) {
	geo, err := disklog.GeometryFor(diskBytes)
	if err != nil {
		t.Fatal(err)
	}
	s := seededSoleRunOn(t, 1, 2, 3, sim.DefaultSettings(), geo, nil)
	c := s.c
	ch := chunkIn(pg0, 1, 0)
	r := &primaryRun{c: c, chunks: [2]core.ChunkID{ch, ch}, span: core.BlockSize, ops: map[core.RequestID]faultOp{}, version: map[core.RequestID][]uint64{},
		kept: map[uint32][]keptChunk{}, sent: map[[2]uint64]Update{}, acked: map[blockVersion][]byte{}, errs: map[string]error{}}
	r.rot = &rotRun{r: r}
	c.onPass = r.pass
	c.record()
	ms := s.members()
	p, q := c.node(ms[0].Disk), c.node(ms[1].Disk)
	submit := func(off, n uint32, fill byte) core.RequestID {
		data := bytes.Repeat([]byte{fill}, int(n))
		id := c.write(pg0, ch, off, data)
		r.ops[id] = faultOp{c: ch, off: off, n: uint32(len(data)), data: data}
		return id
	}
	acked := func(ids ...core.RequestID) {
		for _, id := range ids {
			if rp, ok := s.answered(id, 10_000_000); !ok || rp.Status != StatusOK {
				t.Fatalf("write %d answered %+v %v", id, rp, ok)
			}
		}
		c.settle()
	}
	hang := func(on bool) {
		for _, n := range []int{p, q} {
			c.s.Node(uint32(n)).Disk(0).Hang(on)
		}
	}
	hang(true)
	idX := submit(0, core.BlockSize, 0xaa)
	c.runFor(5_000)
	idY := submit(1000, 64, 0xbb)
	c.runFor(1_000)
	idZ := submit(2000, 64, 0xcc)
	c.runFor(5_000)
	hang(false)
	acked(idX, idY, idZ)
	z := c.newest(p, ch)
	x, y := z-2, z-1
	for _, n := range []int{p, q} {
		r.rot.rotAt(n, ch, 0, sim.DamageRead)
	}
	for _, n := range []int{p, q} {
		c.s.Crash(uint32(n), func(int, int, core.LBA) bool { return false })
		c.s.Restart(uint32(n))
	}
	s.tick(30_000_000)
	if k, ok := r.decision(ch, intervalOf(y)); !ok || k != x {
		t.Fatalf("the decision after Y (%#x) and Z (%#x) kept %#x (%v), want X (%#x): their record is in doubt on both", y, z, k, ok, x)
	}
	if r.ackedKept(idY, y) {
		t.Errorf("the check counts dropped Y (%#x) among the kept writes", y)
	}
	if err := r.errs[invAckedKept]; err != nil {
		t.Errorf("Y (%#x) shared Z's (%#x) record, which rotted on every copy, and the check fails: %v", y, z, err)
	}
}
