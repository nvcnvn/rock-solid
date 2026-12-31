package chunkstore

import (
	"cmp"
	"fmt"
	"math"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// RefillAfter is refill_after: how long a member stays down before it is refilled onto another disk.
const RefillAfter = core.Tick(600_000_000)

// DegradedRefillAfter is degraded_refill_after: refill_after for a member of a PG below min_live.
const DegradedRefillAfter = core.Tick(60_000_000)

// Mark is a member's live mark; up and maintenance count as live.
type Mark uint8

// The live marks.
const (
	MarkUp Mark = iota
	MarkDown
	MarkMaint
)

// Member is one member of a PG: its disk, its live mark, and whether a move or a refill is taking it out once the others have recovered.
type Member struct {
	Disk    uint32
	Mark    Mark
	Leaving bool
}

// PastInterval is an interval of a PG since its last activated one, with that interval's members and the min_live it ran under.
type PastInterval struct {
	Interval uint32
	MinLive  uint8
	Members  []Member
}

// GiveUp is an operator's give-up recorded in a PG's entry: the interval given up, up to which peering skips the PG's intervals, and the chunks it may lose, every chunk of the PG with All or else Chunks in ascending order. With Drop, for an interval that activated, every node drops those chunks on adopting the first table that holds the record. Hear, for a stopped PG, is the disks the table named then that were not gone, in ascending order: each may hold the only copy of a write, so the next peering waits to hear from every one (mustHear).
type GiveUp struct {
	Interval uint32
	All      bool
	Drop     bool
	Chunks   []core.ChunkID
	Hear     []uint32
}

// PGEntry is a PG's entry in the placement table: its members with the primary first, its interval, its last activated interval, the intervals since, whether an operator pinned it, whether its primary reported the interval recovered, its give-ups in ascending order, and the disks it left, in ascending order, each until an interval that started without it recovers: one may hold the only whole copy of a chunk, which recovery then reads from it.
type PGEntry struct {
	Members   []Member
	Interval  uint32
	Activated uint32
	Past      []PastInterval
	Pinned    bool
	Recovered bool
	GiveUps   []GiveUp
	Left      []uint32
}

// Names reports whether e names disk: as a member, in an interval since the last activated one, or among the disks the PG left (Left).
func (e *PGEntry) Names(disk uint32) bool {
	in := func(ms []Member) bool { return slices.ContainsFunc(ms, func(m Member) bool { return m.Disk == disk }) }
	return in(e.Members) || slices.Contains(e.Left, disk) || slices.ContainsFunc(e.Past, func(p PastInterval) bool { return in(p.Members) })
}

// left is the disks e names that are not gone, in ascending order.
func (e *PGEntry) left(gone func(uint32) bool) []uint32 {
	ds := slices.Clone(e.Left)
	for _, m := range e.Members {
		ds = append(ds, m.Disk)
	}
	for _, p := range e.Past {
		for _, m := range p.Members {
			ds = append(ds, m.Disk)
		}
	}
	slices.Sort(ds)
	return slices.DeleteFunc(slices.Compact(ds), gone)
}

// leftSince is the disks an interval of members leaves behind, given left, those its PG left before, and was, the members of the interval it ends.
func leftSince(left []uint32, was, members []Member) []uint32 {
	left = slices.Clone(left)
	for _, m := range was {
		left = append(left, m.Disk)
	}
	slices.Sort(left)
	left = slices.DeleteFunc(slices.Compact(left), func(d uint32) bool {
		return slices.ContainsFunc(members, func(m Member) bool { return m.Disk == d })
	})
	if len(left) == 0 {
		return nil
	}
	return left
}

// leftBehind is the disks a new interval of members leaves behind, given left, those its PG left before, and was, the entry it
// follows: every other disk was names. The past intervals' count too, as an activated report that comes late drops those
// intervals from a later table while one of their disks may hold the last copy of a write.
func leftBehind(left []uint32, was *PGEntry, members []Member, plant placementPlants) []uint32 {
	if !plant.forgetAtLateReport {
		for _, p := range was.Past {
			left = leftSince(left, p.Members, members)
		}
	}
	return leftSince(left, was.Members, members)
}

// givenUp is the interval of e's newest give-up, 0 for none.
func (e *PGEntry) givenUp() uint32 {
	if len(e.GiveUps) == 0 {
		return 0
	}
	return e.GiveUps[len(e.GiveUps)-1].Interval
}

// unfoundGivenUp is the interval of e's newest give-up of chunks left unfound that names c, 0 for none.
func (e *PGEntry) unfoundGivenUp(c core.ChunkID) uint32 {
	for _, g := range slices.Backward(e.GiveUps) {
		if g.Drop && (g.All || slices.Contains(g.Chunks, c)) {
			return g.Interval
		}
	}
	return 0
}

// decisionGivenUp reports whether an operator gave up e's last activated interval with the stopped ones after it, so that no disk peering reaches need say what that interval decided.
func (e *PGEntry) decisionGivenUp() bool {
	return len(e.GiveUps) > 0 && !e.GiveUps[len(e.GiveUps)-1].Drop && e.Activated <= e.givenUp()
}

// mustHear is the disks peering of e's interval waits to hear from whatever their marks, those the give-up of the last activated interval left to hear (GiveUp.Hear); none when no such give-up is e's newest, or an older build recorded it.
func (e *PGEntry) mustHear() []uint32 {
	if !e.decisionGivenUp() {
		return nil
	}
	return e.GiveUps[len(e.GiveUps)-1].Hear
}

// peersFrom is the oldest past interval peering of e's interval reaches: the last activated one, or the one after a newer give-up of a stopped PG. A give-up that drops chunks an activated interval left unfound says nothing of the PG's others, so peering still reaches that interval.
func (e *PGEntry) peersFrom() uint32 {
	switch g := e.givenUp(); {
	case e.decisionGivenUp():
		return g + 1
	default:
		return max(e.Activated, g)
	}
}

// PoolTable is a pool's part of the placement table: the settings its intervals depend on, the
// epoch of the table that last doubled its PGs, and its PGs.
type PoolTable struct {
	ID       core.PoolID
	Replicas uint8
	MinLive  uint8
	Split    uint64
	PGs      []PGEntry
}

// Table is the placement table: its epoch and its pools in ascending ID order.
type Table struct {
	Epoch uint64
	Pools []PoolTable
}

// PoolInputs is a pool as placement reads it: its settings, its disks, a member on any other disk having left the pool, and its Stuck PGs, and whether every PG is whole by its primary's latest report (Watcher.Whole), without which none changes its lead.
type PoolInputs struct {
	ID    core.PoolID
	Pool  Pool
	Disks []Disk
	Stuck []StuckPG
	Whole bool
}

// StuckPG is a Stuck PG of a pool, with the interval and Short of its primary's latest report (LeadState).
type StuckPG struct {
	PG       uint32
	Interval uint32
	Short    uint8
}

// PGInterval names one interval of a PG.
type PGInterval struct {
	PG       core.PGID
	Interval uint32
}

// Edit is an operator's edit of a PG: its members' disks in order, primary first, and whether balance leaves it alone.
type Edit struct {
	PG     core.PGID
	Disks  []uint32
	Pinned bool
}

// PGGiveUp is a give-up of a PG, as CheckGiveUp makes it.
type PGGiveUp struct {
	PG core.PGID
	GiveUp
}

// Inputs are what the next table is computed from beside the previous one: the pools, the PGs whose primary asks for a new interval, the activations and recoveries reported, operators' edits and give-ups, and how many balance moves the table may make, none also holding every PG's lead where it is.
type Inputs struct {
	Now         core.Tick
	Pools       []PoolInputs
	Asks        []PGInterval
	Activations []PGInterval
	Recovered   []PGInterval
	Edits       []Edit
	GiveUps     []PGGiveUp
	Moves       int
	// Budget, above zero, bounds the bytes, as Cost counts them, of the PG changes a table holds;
	// From is the PG the changes of pools that keep their head are taken from.
	Budget int
	Cost   func(pg core.PGID, old, e *PGEntry) int
	From   core.PGID
	plant  placementPlants
}

type placementPlants struct {
	// removeOnActivation removes a leaving member once its PG's interval activates, before its
	// replacement recovered; oldReport removes it on a recovered report for any interval of its PG;
	// editKeepsInterval starts no interval for a table that keeps a PG's disks, in any order;
	// refillSoleHolder has refill and narrow delete a member merely down; dropAllLeaving has refill
	// delete every leaving member once one's disk left the pool.
	removeOnActivation bool
	oldReport          bool
	// forgetAtLateReport has a new interval keep in Left no disk that only the past intervals before the one it ends name.
	forgetAtLateReport bool
	// removePastAsk removes a leaving member on a report of an interval a member asked to end.
	removePastAsk     bool
	editKeepsInterval bool
	refillSoleHolder  bool
	dropAllLeaving    bool
	// swapFull has refill delete a member on a full disk in the table that adds its replacement;
	// parkUnpaired has it park one with no disk eligible to replace it.
	swapFull     bool
	parkUnpaired bool
	// expiryKeepsInterval rewrites a member's mark from maintenance to down in place, starting no interval.
	expiryKeepsInterval bool
	// giveUpFound has a give-up take an activated interval with no chunk unfound and drop every chunk of the PG;
	// giveUpWithCandidate ignores a member down whose disk may return; giveUpNotStopped takes an interval that never
	// activated though its peering still reaches every interval it needs.
	giveUpFound         bool
	giveUpWithCandidate bool
	giveUpNotStopped    bool
	// lostNotStopped has a give-up refused while a member that can prove nothing past a lost record is up.
	lostNotStopped bool
	// reportAcrossSplit has Table.Reported keep a report sent under another pg_count of its pool,
	// from before a split, as if it named a PG of the table's numbering.
	reportAcrossSplit bool
}

// Next computes the table after prev: live marks, settings, splits, asks and activations, leaving members removed on a recovered report for their PG's current interval while its other members stay up and none asked to end it, reports and edits ignored in a pool it splits since they name the parent's PG numbers, every missing member refilled, then up to in.Moves balance moves or, in a pool that needs none, up to leadMoves PGs handed to another member to lead (evenLeads), and each give-up of a PG's current interval whose members, marks and activation the rest leaves as they were. It reports the moves it made, of members and leads. Past in.Budget it makes no moves and holds each pool whose head changes whole, then the other PGs' changes in pool and PG order from in.From, wrapping round, up to the first that would exceed it, which it returns for the next table to start from, leaving that PG and the rest as prev has them.
func Next(prev *Table, in *Inputs) (Table, int, *core.PGID) {
	next, moves := compute(prev, in)
	if in.Budget <= 0 || next.cut(prev, in) == nil {
		return next, moves, nil
	}
	held := *in
	held.Moves = 0
	next, _ = compute(prev, &held)
	return next, 0, next.cut(prev, in)
}

// cut leaves out of t, computed from prev, the changes past in.Budget, as Next does, and returns the first it leaves out.
func (t *Table) cut(prev *Table, in *Inputs) *core.PGID {
	type at struct{ pool, pg int }
	budget := in.Budget
	var rest []at
	for i := range t.Pools {
		p := &t.Pools[i]
		old := prev.pool(p.ID)
		whole := old == nil || old.Head() != p.Head()
		for j := range p.PGs {
			var o *PGEntry
			if old != nil && j < len(old.PGs) {
				o = &old.PGs[j]
			}
			switch {
			case whole && (o == nil || len(old.PGs) != len(p.PGs) || !o.equal(&p.PGs[j])):
				budget -= in.Cost(core.PGID{Pool: p.ID, Index: uint32(j)}, o, &p.PGs[j])
			case !whole && !o.equal(&p.PGs[j]):
				rest = append(rest, at{i, j})
			}
		}
	}
	from := slices.IndexFunc(rest, func(a at) bool {
		return cmp.Or(cmp.Compare(t.Pools[a.pool].ID, in.From.Pool), cmp.Compare(uint32(a.pg), in.From.Index)) >= 0
	})
	if from < 0 {
		from = 0
	}
	order := slices.Concat(rest[from:], rest[:from])
	for i, a := range order {
		p := &t.Pools[a.pool]
		old := prev.pool(p.ID)
		pg := core.PGID{Pool: p.ID, Index: uint32(a.pg)}
		if budget -= in.Cost(pg, &old.PGs[a.pg], &p.PGs[a.pg]); budget >= 0 {
			continue
		}
		for _, b := range order[i:] {
			t.Pools[b.pool].PGs[b.pg] = prev.pool(t.Pools[b.pool].ID).PGs[b.pg]
		}
		return &pg
	}
	return nil
}

func compute(prev *Table, in *Inputs) (Table, int) {
	pools := slices.Clone(in.Pools)
	slices.SortFunc(pools, func(a, b PoolInputs) int { return cmp.Compare(a.ID, b.ID) })
	next := Table{Epoch: prev.Epoch + 1, Pools: make([]PoolTable, len(pools))}
	moves := 0
	for i := range pools {
		var old *PoolTable
		if j, ok := slices.BinarySearchFunc(prev.Pools, pools[i].ID, func(t PoolTable, id core.PoolID) int { return cmp.Compare(t.ID, id) }); ok {
			old = &prev.Pools[j]
		}
		var n int
		next.Pools[i], n = nextPool(old, &pools[i], in, moves)
		moves += n
		if old != nil {
			next.Pools[i].Split = old.Split
			if len(old.PGs) != len(next.Pools[i].PGs) {
				next.Pools[i].Split = next.Epoch
			}
		}
	}
	return next, moves
}

// placer is one pool's computation: its disks by ascending ID with their targets and member counts.
type placer struct {
	pool    Pool
	ran     uint8
	now     core.Tick
	plant   placementPlants
	disks   []Disk
	target  []float64
	load    []int
	base    []PGEntry
	entries []PGEntry
}

func nextPool(old *PoolTable, in *PoolInputs, all *Inputs, moved int) (PoolTable, int) {
	p := in.Pool
	n := int(p.PGCount)
	base := make([]PGEntry, n)
	split := false
	switch {
	case old == nil:
	case len(old.PGs) == n:
		copy(base, old.PGs)
	case 2*len(old.PGs) == n:
		split = true
		for i := range base {
			base[i] = old.PGs[i/2]
		}
	default:
		panic(fmt.Sprintf("chunkstore: pool %d's pg_count went from %d to %d", in.ID, len(old.PGs), n))
	}
	settings := old != nil && (int(old.Replicas) != p.Replicas || int(old.MinLive) != p.MinLive)

	ran := uint8(p.MinLive)
	if old != nil {
		ran = old.MinLive
	}
	pl := &placer{pool: p, ran: ran, now: all.Now, plant: all.plant, disks: slices.Clone(in.Disks), base: base, entries: make([]PGEntry, n)}
	slices.SortFunc(pl.disks, func(a, b Disk) int { return cmp.Compare(a.ID, b.ID) })
	pl.target = p.targets(pl.disks, all.Now)
	pl.load = make([]int, len(pl.disks))
	asked := make([]bool, n)
	for _, a := range all.Asks {
		if a.PG.Pool == in.ID && int(a.PG.Index) < n && a.Interval == base[a.PG.Index].Interval {
			asked[a.PG.Index] = true
		}
	}
	gaveUp := make([]*GiveUp, n)
	for i, g := range all.GiveUps {
		if !split && g.PG.Pool == in.ID && int(g.PG.Index) < n && g.Interval == base[g.PG.Index].Interval {
			gaveUp[g.PG.Index] = &all.GiveUps[i].GiveUp
		}
	}
	edits := make([]*Edit, n)
	for i, ed := range all.Edits {
		if !split && ed.PG.Pool == in.ID && int(ed.PG.Index) < n && pl.accepts(&ed) {
			edits[ed.PG.Index] = &all.Edits[i]
		}
	}
	for i := range base {
		e := &pl.entries[i]
		*e = base[i]
		e.Members = slices.Clone(e.Members)
		e.Past = slices.Clone(e.Past)
		if g := gaveUp[i]; g != nil {
			e.GiveUps = append(slices.Clone(e.GiveUps), *g)
		}
		if ed := edits[i]; ed != nil {
			e.Members, e.Pinned = e.Members[:0], ed.Pinned
			for _, d := range ed.Disks {
				e.Members = append(e.Members, Member{Disk: d})
			}
		}
		for j := range e.Members {
			e.Members[j].Mark = MarkDown
			if k := pl.find(e.Members[j].Disk); k >= 0 {
				e.Members[j].Mark = pl.disks[k].Mark
			}
		}
		for _, m := range e.Members {
			if k := pl.find(m.Disk); k >= 0 && !m.Leaving {
				pl.load[k]++
			}
		}
	}
	for _, a := range all.Activations {
		if !split && a.PG.Pool == in.ID && int(a.PG.Index) < n {
			e := &pl.entries[a.PG.Index]
			if a.Interval > e.Activated && a.Interval <= e.Interval {
				e.Activated = a.Interval
				e.Past = slices.DeleteFunc(e.Past, func(pi PastInterval) bool { return pi.Interval < a.Interval })
			}
			if all.plant.removeOnActivation && a.Interval == e.Interval && recovers(e.Members) {
				e.dropLeaving()
			}
		}
	}
	for _, r := range all.Recovered {
		if !split && r.PG.Pool == in.ID && int(r.PG.Index) < n && (!asked[r.PG.Index] || all.plant.removePastAsk) {
			if e := &pl.entries[r.PG.Index]; (r.Interval == e.Interval || all.plant.oldReport && r.Interval < e.Interval) && recovers(e.Members) {
				e.dropLeaving()
				e.Recovered, e.Left = true, nil
			}
		}
	}
	short := make([]uint8, n)
	for _, s := range in.Stuck {
		if !split && int(s.PG) < n && s.Interval == base[s.PG].Interval {
			short[s.PG] = s.Short
		}
	}
	for i := range pl.entries {
		pl.refill(&pl.entries[i], &base[i], short[i])
	}
	pl.orderNew()
	moves := pl.balance(max(0, all.Moves-moved))
	if moves == 0 && all.Moves > moved && in.Whole && !split && !settings && !slices.Contains(asked, true) && !slices.ContainsFunc(gaveUp, func(g *GiveUp) bool { return g != nil }) {
		moves = pl.evenLeads()
	}
	for i := range pl.entries {
		e, b := &pl.entries[i], &base[i]
		// A give-up commits interval k+1 as a copy of k, else peering of k+1 skips k without reaching k's members.
		if gaveUp[i] != nil && (settings || e.Activated != b.Activated || !slices.Equal(e.Members, b.Members)) {
			e.GiveUps, gaveUp[i] = b.GiveUps, nil
		}
		if b.Interval > 0 && (slices.Equal(e.Members, b.Members) || all.plant.editKeepsInterval && sameDisks(e.Members, b.Members) || all.plant.expiryKeepsInterval && expiredOnly(e.Members, b.Members)) && !settings && !split && !asked[i] && gaveUp[i] == nil {
			continue
		}
		if b.Interval > 0 {
			e.Past = append(e.Past, PastInterval{Interval: b.Interval, MinLive: ran, Members: b.Members})
		}
		e.Interval, e.Recovered, e.Left = b.Interval+1, false, leftBehind(e.Left, b, e.Members, all.plant)
	}
	return PoolTable{ID: in.ID, Replicas: uint8(p.Replicas), MinLive: uint8(p.MinLive), PGs: pl.entries}, moves
}

func expiredOnly(a, b []Member) bool {
	return slices.EqualFunc(a, b, func(x, y Member) bool {
		return x == y || x.Disk == y.Disk && x.Leaving == y.Leaving && y.Mark == MarkMaint && x.Mark == MarkDown
	})
}

func sameDisks(a, b []Member) bool {
	return len(a) == len(b) && !slices.ContainsFunc(a, func(m Member) bool {
		return !slices.ContainsFunc(b, func(o Member) bool { return o.Disk == m.Disk })
	})
}

// accepts reports whether an operator's edit keeps the pool's rules: no more disks than its width, no disk twice and no domain over perDomain; nextPool ignores any other.
func (pl *placer) accepts(ed *Edit) bool {
	if len(ed.Disks) > pl.pool.width() {
		return false
	}
	for j, d := range ed.Disks {
		if slices.Contains(ed.Disks[:j], d) {
			return false
		}
		k := pl.find(d)
		if k < 0 {
			continue
		}
		same := 0
		for _, o := range ed.Disks[:j] {
			if ko := pl.find(o); ko >= 0 && pl.pool.domainOf(&pl.disks[ko]) == pl.pool.domainOf(&pl.disks[k]) {
				same++
			}
		}
		if same >= pl.pool.perDomain() {
			return false
		}
	}
	return true
}

// narrow brings e's members but the leaving ones down to the width after replicas went down: it deletes a member whose disk left the pool, and marks the one it would otherwise drop, its last down member or else its last, leaving, so that it goes once the others have recovered; a PG with a leaving member keeps the rest until its removal.
func (pl *placer) narrow(e, base *PGEntry) {
	for len(e.Members)-leavingIn(e.Members) > pl.pool.width() {
		j := len(e.Members) - 1
		for j >= 0 && (e.Members[j].Leaving || !pl.gone(e, base, j)) {
			j--
		}
		if j >= 0 {
			if k := pl.find(e.Members[j].Disk); k >= 0 {
				pl.load[k]--
			}
			e.Members = slices.Delete(e.Members, j, j+1)
			continue
		}
		if e.leaving() >= 0 {
			return
		}
		j = len(e.Members) - 1
		if k := lastDown(e.Members); k >= 0 {
			j = k
		}
		e.Members[j].Leaving = true
		if k := pl.find(e.Members[j].Disk); k >= 0 {
			pl.load[k]--
		}
	}
}

// recovers reports whether every member but the leaving ones is up, as a recovered report needs: a table that marks one otherwise ignores the report.
func recovers(ms []Member) bool {
	return !slices.ContainsFunc(ms, func(m Member) bool { return !m.Leaving && m.Mark != MarkUp })
}

func leavingIn(ms []Member) int {
	n := 0
	for _, m := range ms {
		if m.Leaving {
			n++
		}
	}
	return n
}

func (e *PGEntry) leaving() int {
	return slices.IndexFunc(e.Members, func(m Member) bool { return m.Leaving })
}

func (e *PGEntry) dropLeaving() {
	e.Members = slices.DeleteFunc(e.Members, func(m Member) bool { return m.Leaving })
}

func lastDown(ms []Member) int {
	for j := len(ms) - 1; j >= 0; j-- {
		if ms[j].Mark == MarkDown {
			return j
		}
	}
	return -1
}

// targets gives each disk its target in members, zero for a disk that sheds its members at now: its domain's water-filled share of the others, split within the domain by capacity.
func (p Pool) targets(disks []Disk, now core.Tick) []float64 {
	return p.targetsIn(new(targetBuf), disks, now)
}

// targetBuf holds targets' arrays between calls.
type targetBuf struct {
	caps, domainCaps []uint64
	domains          []uint32
	domainOf         []int
	share, target    []float64
	capped           []bool
}

// zeroed is n zero values in s's array when it has room.
func zeroed[T any](s []T, n int) []T {
	s = slices.Grow(s[:0], n)[:n]
	clear(s)
	return s
}

// targetsIn is targets in b's arrays, which the result shares.
func (p Pool) targetsIn(b *targetBuf, disks []Disk, now core.Tick) []float64 {
	caps, domains, domainCaps, domainOf := zeroed(b.caps, len(disks)), b.domains[:0], b.domainCaps[:0], zeroed(b.domainOf, len(disks))
	for i := range disks {
		d := &disks[i]
		if !d.sheds(now) {
			_, caps[i] = p.diskCapacity(d)
		}
		j := slices.Index(domains, p.domainOf(d))
		if j < 0 {
			j = len(domains)
			domains, domainCaps = append(domains, p.domainOf(d)), append(domainCaps, 0)
		}
		domainOf[i] = j
		domainCaps[j] += caps[i]
	}
	capped := zeroed(b.capped, len(domainCaps))
	share := waterFill(zeroed(b.share, len(domainCaps)), capped, domainCaps, float64(p.perDomain())/float64(p.width()))
	target := zeroed(b.target, len(disks))
	for i, j := range domainOf {
		if caps[i] > 0 {
			target[i] = share[j] * float64(caps[i]) / float64(domainCaps[j]) * float64(p.PGCount) * float64(p.width())
		}
	}
	*b = targetBuf{caps: caps, domainCaps: domainCaps, domains: domains, domainOf: domainOf, share: share, target: target, capped: capped}
	return target
}

// sheds reports whether d gives up its members at now: it drains, or its members are refilled for having been down for refill_after or at an operator's ask.
func (d *Disk) sheds(now core.Tick) bool {
	return d.Drain || d.Mark == MarkDown && (d.Refill || d.downFor(now) >= RefillAfter)
}

func (d *Disk) downFor(now core.Tick) core.Tick { return now - min(d.DownSince, now) }

func (pl *placer) find(id uint32) int {
	k, ok := slices.BinarySearchFunc(pl.disks, id, func(d Disk, id uint32) int { return cmp.Compare(d.ID, id) })
	if !ok {
		return -1
	}
	return k
}

// refill drops the leaving members whose disks left the pool, narrows e, keeps a leaving member in place of a missing member or where the width needs it, replaces a member whose disk left the pool, marks another missing member, or a full one (placer.full) at a place of base's members in short, leaving beside its replacement while e is under maxMembers, and adds members until all but the leaving ones fill the width, each on the eligible disk furthest below its target; a member with no eligible disk stays.
func (pl *placer) refill(e *PGEntry, base *PGEntry, short uint8) {
	// A member merely down stays however long, leaving: the member that replaces it is no copy
	// until the recovered report, and may never become one if the old member holds the only copy,
	// while activations with the new member live drop the past intervals that would have made
	// peering wait for it.
	if slices.ContainsFunc(e.Members, func(m Member) bool { return m.Leaving && pl.find(m.Disk) < 0 }) {
		e.Members = slices.DeleteFunc(e.Members, func(m Member) bool { return m.Leaving && (pl.plant.dropAllLeaving || pl.find(m.Disk) < 0) })
	}
	pl.narrow(e, base)
	for j := 0; j < len(e.Members); j++ {
		if e.Members[j].Leaving {
			continue
		}
		full := pl.full(e, base, j, short)
		if !full && !pl.missing(e, base, j) {
			continue
		}
		gone := pl.gone(e, base, j) || full && pl.plant.swapFull
		o := pl.find(e.Members[j].Disk)
		switch {
		case !full && pl.stay(e, j):
			if o >= 0 {
				pl.load[o]--
			}
			if gone {
				e.Members = slices.Delete(e.Members, j, j+1)
			} else {
				e.park(j)
			}
			j--
		case gone:
			if k := pl.pick(e, j); k >= 0 {
				pl.swap(e, j, k)
			}
		case len(e.Members) < maxMembers:
			if k := pl.pick(e, j); k >= 0 {
				e.Members = append(e.Members, Member{Disk: pl.disks[k].ID})
				e.park(j)
				pl.load[o]--
				pl.load[k]++
				j--
			} else if full && pl.plant.parkUnpaired {
				e.park(j)
				pl.load[o]--
				j--
			}
		}
	}
	for len(e.Members)-leavingIn(e.Members) < pl.pool.width() && pl.stay(e, -1) {
	}
	for len(e.Members)-leavingIn(e.Members) < pl.pool.width() {
		k := pl.pick(e, -1)
		if k < 0 {
			return
		}
		e.Members = append(e.Members, Member{Disk: pl.disks[k].ID})
		pl.load[k]++
	}
}

// park marks e's member j leaving and takes it behind the others, so that on its return it does not lead while one of them is up.
func (e *PGEntry) park(j int) {
	m := e.Members[j]
	m.Leaving = true
	e.Members = append(slices.Delete(e.Members, j, j+1), m)
}

// stay makes e's first leaving member whose disk is up, not draining and not at its log reserve and whose domain has room an ordinary member in place of member out (-1 for none), and reports whether there was one.
func (pl *placer) stay(e *PGEntry, out int) bool {
	for j := range e.Members {
		k := pl.find(e.Members[j].Disk)
		if e.Members[j].Leaving && k >= 0 && pl.disks[k].Mark == MarkUp && !pl.disks[k].Drain && !pl.disks[k].atReserve() && pl.room(e, k, out) {
			e.Members[j].Leaving = false
			pl.load[k]++
			return true
		}
	}
	return false
}

// gone reports whether refill deletes e's member j, nothing being left to lose: its disk left the pool.
func (pl *placer) gone(e, base *PGEntry, j int) bool {
	return pl.find(e.Members[j].Disk) < 0 || pl.plant.refillSoleHolder && pl.missing(e, base, j)
}

// missing reports whether e's member j is refilled: its disk left the pool, or it has been down for refill_after, or for degraded_refill_after with e below min_live, or an operator asked it refilled, and peering does not wait for it anyway.
func (pl *placer) missing(e, base *PGEntry, j int) bool {
	m := e.Members[j]
	k := pl.find(m.Disk)
	if k < 0 {
		return true
	}
	if m.Mark != MarkDown {
		return false
	}
	down := pl.disks[k].downFor(pl.now)
	if !pl.disks[k].Refill && down < RefillAfter && (down < DegradedRefillAfter || live(e.Members) >= pl.pool.MinLive) {
		return false
	}
	return !pl.waits(m.Disk, e, base)
}

// full reports whether e's member j is up on a disk at its log reserve, at a place of base's members whose bit is set in short: its PG is Stuck, and its primary reports it lacking copies, which it takes no more of.
func (pl *placer) full(e, base *PGEntry, j int, short uint8) bool {
	m := e.Members[j]
	k := pl.find(m.Disk)
	p := slices.IndexFunc(base.Members, func(b Member) bool { return b.Disk == m.Disk })
	return k >= 0 && m.Mark == MarkUp && pl.disks[k].atReserve() && p >= 0 && p < maxMembers && short&(1<<p) != 0
}

// atReserve reports whether d's log takes no chunk's copy above its reserve, as a primary's recovery gate counts it with no grant out.
func (d *Disk) atReserve() bool {
	return d.Blocks > 0 && d.Live+d.Reserve+core.BlocksPerChunk > d.Blocks
}

// waits reports whether peering waits for disk in e, whose interval before this table is base's: it was the only live member of an interval since the last activated one that accepted writes.
func (pl *placer) waits(disk uint32, e, base *PGEntry) bool {
	return pl.awaited(disk, e.Past) || pl.awaited(disk, []PastInterval{{base.Interval, pl.ran, base.Members}})
}

// awaited reports whether disk was the only live member of an interval that accepted writes, among intervals, so peering waits for it.
func (pl *placer) awaited(disk uint32, intervals []PastInterval) bool {
	for _, pi := range intervals {
		if pi.MinLive <= 1 && live(pi.Members) == 1 && slices.ContainsFunc(pi.Members, func(m Member) bool { return m.Disk == disk && m.Mark == MarkUp }) {
			return true
		}
	}
	return false
}

func live(ms []Member) int {
	n := 0
	for _, m := range ms {
		if m.Mark != MarkDown {
			n++
		}
	}
	return n
}

// pick is the eligible disk for e whose fill after one more member is furthest below its target, the lowest ID on a tie, replacing member out (-1 for none); -1 if none is eligible.
func (pl *placer) pick(e *PGEntry, out int) int {
	best := -1
	for k := range pl.disks {
		if pl.eligible(e, k, out) && (best < 0 || pl.after(k) < pl.after(best)) {
			best = k
		}
	}
	return best
}

func (pl *placer) after(k int) float64 { return float64(pl.load[k]+1) / pl.target[k] }

// refills reports whether peering waits for e's member j, in a table whose pool runs under minLive, and otherwise whether placement would refill the member once it is down long enough, e being under maxMembers and some disk of in being eligible to take it at now.
func refills(in *PoolInputs, minLive uint8, e *PGEntry, j int, now core.Tick) (waits, refilled bool) {
	pl := &placer{pool: in.Pool, ran: minLive, now: now, disks: slices.Clone(in.Disks)}
	slices.SortFunc(pl.disks, func(a, b Disk) int { return cmp.Compare(a.ID, b.ID) })
	pl.target = in.Pool.targets(pl.disks, now)
	pl.load = make([]int, len(pl.disks))
	if pl.waits(e.Members[j].Disk, e, e) {
		return true, false
	}
	return false, len(e.Members) < maxMembers && pl.pick(e, j) >= 0
}

// NoDestination reports the first PG of pt with a member on disk, not leaving, that no disk of in is
// eligible to take at now, as placement picks a destination, false for none.
func NoDestination(pt *PoolTable, in *PoolInputs, disk uint32, now core.Tick) (uint32, bool) {
	pl := &placer{pool: in.Pool, now: now, disks: slices.Clone(in.Disks)}
	slices.SortFunc(pl.disks, func(a, b Disk) int { return cmp.Compare(a.ID, b.ID) })
	pl.target = in.Pool.targets(pl.disks, now)
	pl.load = make([]int, len(pl.disks))
	for i := range pt.PGs {
		e := &pt.PGs[i]
		for j, m := range e.Members {
			if m.Disk == disk && !m.Leaving && pl.pick(e, j) < 0 {
				return uint32(i), true
			}
		}
	}
	return 0, false
}

// eligible reports whether disk k may take a member of e in place of member out: it is up with a target, not at its log reserve, not in e, and its domain holds fewer than perDomain of e's other members but the leaving ones.
func (pl *placer) eligible(e *PGEntry, k, out int) bool {
	d := &pl.disks[k]
	if d.Mark != MarkUp || pl.target[k] == 0 || d.atReserve() || slices.ContainsFunc(e.Members, func(m Member) bool { return m.Disk == d.ID }) {
		return false
	}
	return pl.room(e, k, out)
}

// room reports whether disk k's domain holds fewer than perDomain of e's members but member out and the leaving ones.
func (pl *placer) room(e *PGEntry, k, out int) bool {
	domain, same := pl.pool.domainOf(&pl.disks[k]), 0
	for j, m := range e.Members {
		if o := pl.find(m.Disk); j != out && !m.Leaving && o >= 0 && pl.pool.domainOf(&pl.disks[o]) == domain {
			same++
		}
	}
	return same < pl.pool.perDomain()
}

func (pl *placer) swap(e *PGEntry, j, k int) {
	if o := pl.find(e.Members[j].Disk); o >= 0 {
		pl.load[o]--
	}
	e.Members[j] = Member{Disk: pl.disks[k].ID}
	pl.load[k]++
}

// leadUnit is one PG led, as leadsOver counts: a multiple of every PG width up to maxMembers.
const leadUnit = 840

// leadsOver is, by disk, the PGs it leads less its share, in leadUnits: a PG of n members adds 1/n to each one's share, so the shares follow the members, which follow capacity.
func (pl *placer) leadsOver() []int {
	over := make([]int, len(pl.disks))
	for i := range pl.entries {
		ms := pl.entries[i].Members
		for j, m := range ms {
			if k := pl.find(m.Disk); k >= 0 {
				over[k] -= leadUnit / len(ms)
				if j == 0 {
					over[k] += leadUnit
				}
			}
		}
	}
	return over
}

// betterLead is the place of e's member furthest below its share of leads and how far below its first member that is; handing it the lead evens the two only when that is above one leadUnit.
func (pl *placer) betterLead(e *PGEntry, over []int) (place, gap int) {
	if len(e.Members) == 0 {
		return 0, 0
	}
	first := pl.find(e.Members[0].Disk)
	if first < 0 {
		return 0, 0
	}
	for j, m := range e.Members {
		if k := pl.find(m.Disk); k >= 0 && over[first]-over[k] > gap {
			place, gap = j, over[first]-over[k]
		}
	}
	return place, gap
}

// handLead puts e's member at place first, the others keeping their order.
func (pl *placer) handLead(e *PGEntry, place int, over []int) {
	m := e.Members[place]
	over[pl.find(e.Members[0].Disk)] -= leadUnit
	over[pl.find(m.Disk)] += leadUnit
	e.Members = slices.Insert(slices.Delete(e.Members, place, place+1), 0, m)
}

// orderNew orders the members of PGs no table held before so that each disk leads its share. Each hand-over lowers Σ over², so the loop ends.
func (pl *placer) orderNew() {
	if !slices.ContainsFunc(pl.base, func(b PGEntry) bool { return b.Interval == 0 }) {
		return
	}
	over := pl.leadsOver()
	for again := true; again; {
		again = false
		for i := range pl.entries {
			if pl.base[i].Interval > 0 {
				continue
			}
			if place, gap := pl.betterLead(&pl.entries[i], over); gap > leadUnit {
				pl.handLead(&pl.entries[i], place, over)
				again = true
			}
		}
	}
}

// leadMoves is the most PGs of a pool one table hands to another of their members to lead.
const leadMoves = 4

// evenLeads hands up to leadMoves unpinned PGs to a member further below its share of leads, the widest gaps first, and returns how many. Every PG must be recovered with all its members up and unchanged since, so no hand-over meets a copy, a member behind or a member's restart, and the next ones wait until these have recovered. A gap of one leadUnit or less stays, so no lead goes back.
func (pl *placer) evenLeads() int {
	if pl.pool.Data > 0 {
		return 0
	}
	for i := range pl.entries {
		e := &pl.entries[i]
		if !e.Recovered || e.leaving() >= 0 || !recovers(e.Members) || !slices.Equal(e.Members, pl.base[i].Members) {
			return 0
		}
	}
	over := pl.leadsOver()
	for n := range leadMoves {
		pg, to, widest := -1, 0, leadUnit
		for i := range pl.entries {
			if pl.entries[i].Pinned {
				continue
			}
			if place, gap := pl.betterLead(&pl.entries[i], over); gap > widest {
				pg, to, widest = i, place, gap
			}
		}
		if pg < 0 {
			return n
		}
		pl.handLead(&pl.entries[pg], to, over)
	}
	return leadMoves
}

// margin is a disk's fill margin in members: max(5% of its target, 1 member).
func margin(target float64) float64 { return max(0.05*target, 1) }

func (pl *placer) ratio(k int) float64 {
	switch {
	case pl.target[k] > 0:
		return float64(pl.load[k]) / pl.target[k]
	case pl.load[k] > 0:
		return math.Inf(1)
	}
	return 0
}

// converged reports whether every disk is within its fill margin, a disk with no target holding no member.
func (pl *placer) converged() bool {
	for k, t := range pl.target {
		if t == 0 && pl.load[k] > 0 || t > 0 && math.Abs(float64(pl.load[k])-t) > margin(t) {
			return false
		}
	}
	return true
}

// balance makes up to limit moves while some disk is outside its fill margin: from the disk furthest above its target that has an up member of an unpinned PG to the eligible disk furthest below, if that leaves it no higher than the source; else one that brings a disk outside its margin nearer it and takes none outside its own; else one that makes room for such a move. While a disk that keeps its members has no known size, only disks that shed theirs are sources.
func (pl *placer) balance(limit int) int {
	held := slices.ContainsFunc(pl.disks, func(d Disk) bool { return d.Blocks == 0 && !d.sheds(pl.now) })
	var order []int
	dests := make([]int, len(pl.disks))
	moves := 0
	// Each move lowers, in order of precedence, the members on disks without a target, the members
	// outside margins, or Σ load²/target, so the loop ends.
	for moves < limit && !pl.converged() {
		order = order[:0]
		for k := range dests {
			dests[k] = k
			if !held || pl.disks[k].sheds(pl.now) {
				order = append(order, k)
			}
		}
		slices.SortStableFunc(order, func(a, b int) int { return cmp.Compare(pl.ratio(b), pl.ratio(a)) })
		slices.SortStableFunc(dests, func(a, b int) int { return cmp.Compare(pl.after(a), pl.after(b)) })
		if !pl.moveOne(order, dests) && !pl.moveNearer(order, dests) && !pl.makeRoom(order, dests) {
			break
		}
		moves++
	}
	return moves
}

func (pl *placer) moveOne(order, dests []int) bool {
	for _, src := range order {
		if pl.ratio(src) <= 1 {
			return false
		}
		srcAfter := math.Inf(1)
		if pl.target[src] > 0 {
			srcAfter = float64(pl.load[src]-1) / pl.target[src]
		}
		for _, k := range dests {
			if pl.target[k] == 0 || pl.after(k) >= srcAfter+1e-9 {
				break
			}
			if pl.move(src, k) {
				return true
			}
		}
	}
	return false
}

// moveNearer moves a member from a disk above its margin, or to one below it, keeping both within their margins on the other side.
func (pl *placer) moveNearer(order, dests []int) bool {
	for _, src := range order {
		t, n := pl.target[src], float64(pl.load[src])
		if n == 0 || n-1 < t-margin(t) {
			continue
		}
		for _, k := range dests {
			tk, nk := pl.target[k], float64(pl.load[k])
			if tk > 0 && nk+1 <= tk+margin(tk) && (n > t+margin(t) || t == 0 || nk < tk-margin(tk)) && pl.move(src, k) {
				return true
			}
		}
	}
	return false
}

// makeRoom moves a member off a disk at its margin's top that a disk above its margin could move to, onto a disk that stays within its margin, lowering Σ load²/target; the next move is then a nearer one.
func (pl *placer) makeRoom(order, dests []int) bool {
	for _, src := range order {
		if t := pl.target[src]; float64(pl.load[src]) <= t+margin(t) {
			continue
		}
		for _, k := range order {
			tk, nk := pl.target[k], float64(pl.load[k])
			if tk == 0 || nk-1 < tk-margin(tk) || pl.movable(src, k) < 0 {
				continue
			}
			for _, j := range dests {
				tj, nj := pl.target[j], float64(pl.load[j])
				if j != src && tj > 0 && nj+1 <= tj+margin(tj) && (2*nj+1)/tj < (2*nk-1)/tk && pl.move(k, j) {
					return true
				}
			}
		}
	}
	return false
}

// move adds disk k to the lowest unpinned PG with no leaving member whose up member on disk src it may replace, marking that member leaving, if there is one; the PG's interval must be recovered and its members unchanged since, so each is complete when the move starts.
func (pl *placer) move(src, k int) bool {
	i := pl.movable(src, k)
	if i < 0 {
		return false
	}
	e := &pl.entries[i]
	e.Members[slices.Index(e.Members, Member{Disk: pl.disks[src].ID, Mark: MarkUp})].Leaving = true
	e.Members = append(e.Members, Member{Disk: pl.disks[k].ID})
	pl.load[src]--
	pl.load[k]++
	return true
}

// movable returns the PG move would move from disk src to disk k, or -1.
func (pl *placer) movable(src, k int) int {
	id := pl.disks[src].ID
	for i := range pl.entries {
		e := &pl.entries[i]
		j := slices.Index(e.Members, Member{Disk: id, Mark: MarkUp})
		if j >= 0 && !e.Pinned && e.Recovered && e.leaving() < 0 && slices.Equal(e.Members, pl.base[i].Members) && pl.eligible(e, k, j) {
			return i
		}
	}
	return -1
}

// Recovered reports whether every PG of p records a recovered report for its current interval, so none has a leaving member and balance may move any unpinned one.
func (p *PoolTable) Recovered() bool {
	return !slices.ContainsFunc(p.PGs, func(e PGEntry) bool { return !e.Recovered })
}
