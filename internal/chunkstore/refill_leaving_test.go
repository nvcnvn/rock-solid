package chunkstore

import (
	"bytes"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// No write in flight: X was acknowledged on both disks of a rep2 pool. One disk is out long enough to be refilled, the other goes before the refill member has copied X and is refilled too. Both old disks come back whole, both still members, X reads, and the recovered report ends the wider PG.
func TestARefillKeepsTheLastSourceOfAPG(t *testing.T) {
	t.Parallel()
	if err := lastSourceRun(t, nil, true, ""); err != nil {
		t.Fatal(err)
	}
}

// lastSourceRun runs that scenario under plant, if any, checking what the rule keeps only if strict, keeping its conformance trace if named, and returns what the simulator's invariants find.
func lastSourceRun(t *testing.T, plant func(*authority), strict bool, name string) error {
	r := newSoleRun(t, 2, 2, 5)
	c := r.c
	if plant != nil {
		plant(r.a)
		c.planted = true
	}
	if name != "" {
		c.conformBegin()
	}
	ch := chunkIn(pg0, 1, 0)
	x := bytes.Repeat([]byte{0x11}, core.BlockSize)
	id := c.write(pg0, ch, 0, x)
	c.until(id)
	r.acked[ch] = c.cl.replies[id].Version
	c.settle()
	ms := r.members()
	d1, d2 := ms[0].Disk, ms[1].Disk
	for n := range c.reps {
		c.reps[n].plant.noRecovery = true
	}
	r.lose(d2)
	r.tick(DegradedRefillAfter + 2_000_000)
	ms = r.members()
	if j := slices.IndexFunc(ms, func(m Member) bool { return m.Disk == d2 }); strict && (j < 0 || !ms[j].Leaving || len(ms) != 3) {
		t.Fatalf("after the first refill: members %v", ms)
	}
	r.lose(d1)
	r.tick(DegradedRefillAfter + 2_000_000)
	if ms = r.members(); strict && (!slices.ContainsFunc(ms, func(m Member) bool { return m.Disk == d1 && m.Leaving }) || len(ms) != 4) {
		t.Fatalf("after the second refill: members %v", ms)
	}
	r.back(d1)
	r.publish()
	r.back(d2)
	for n := range c.reps {
		c.reps[n].plant.noRecovery = false
	}
	r.tick(5_000_000)
	if c.found != nil || !strict {
		return c.found
	}
	if rp, got := r.read(ch); rp.Status != StatusOK || !bytes.Equal(got, x) {
		t.Fatalf("X read back %+v with two whole copies on disks %d and %d, members %v", rp, d1, d2, r.members())
	}
	if ms = r.members(); len(ms) != 2 || slices.ContainsFunc(ms, func(m Member) bool { return m.Disk == d1 || m.Disk == d2 }) {
		t.Fatalf("the recovered report left members %v", ms)
	}
	if name != "" {
		conformWrite(t, name, c)
	}
	return nil
}

// The stale Stay: disk 2 is refilled and returns, lacking Y, acknowledged on disk 1 and on the refill member, which lists the chunk (loneWriteOK). Disk 1 goes and stays out for refill_after, and the leaving disk 2 takes its place: disk 1 stays, leaving, the only source of Y.
func TestAStayKeepsTheLastSource(t *testing.T) {
	t.Parallel()
	if err := staySourceRun(t, nil, ""); err != nil {
		t.Fatal(err)
	}
}

// staySourceRun runs that scenario under plant, if any, keeping its conformance trace if named, and returns what the simulator's invariants find. Named, Y goes to a chunk the refill member does not list, which needs neither noDegradedHold nor recovery, so the trace holds no planted step, and the leaving member, never removed, takes the place.
func staySourceRun(t *testing.T, plant func(*authority), name string) error {
	r := newSoleRun(t, 2, 2, 5)
	c := r.c
	if plant != nil {
		plant(r.a)
		c.planted = true
	}
	if name != "" {
		c.conformBegin()
	}
	ch := chunkIn(pg0, 1, 0)
	x := bytes.Repeat([]byte{0x11}, core.BlockSize)
	c.until(c.write(pg0, ch, 0, x))
	c.settle()
	ms := r.members()
	d1, d2 := ms[0].Disk, ms[1].Disk
	for n := range c.reps {
		c.reps[n].plant.noRecovery = true
	}
	r.lose(d2)
	r.tick(DegradedRefillAfter + 2_000_000)
	ych := ch
	if name != "" {
		ych = chunkIn(pg0, 1, 1)
	}
	id := c.write(pg0, ych, 0, bytes.Repeat([]byte{0x22}, core.BlockSize))
	var rp Response
	var ok bool
	if name == "" {
		rp, ok = r.loneWriteOK(id, 5_000_000)
	} else {
		rp, ok = r.answered(id, 5_000_000)
	}
	if !ok || rp.Status != StatusOK {
		t.Fatalf("Y answered %+v, %v, members %v", rp, ok, r.members())
	}
	r.acked[ych] = rp.Version
	r.back(d2)
	r.tick(2_000_000)
	r.lose(d1)
	r.tick(RefillAfter + 2_000_000)
	if c.found != nil {
		return c.found
	}
	if ms = r.members(); !slices.ContainsFunc(ms, func(m Member) bool { return m.Disk == d1 && m.Leaving }) {
		t.Fatalf("members %v: disk %d leaving expected", ms, d1)
	}
	if name != "" {
		conformWrite(t, name, c)
	}
	return nil
}

// leavingPG is a rep2 PG on 4 nodes with min_live 2 and members a and b, b refilled after degraded_refill_after, so that it leaves beside c.
func leavingPG(t *testing.T) (l *layout, a, b, c uint32) {
	p := rep(2, 1)
	p.MinLive = 2
	l = placed(t, nodesOf(p, 4, 1, 2))
	e := l.pools().PGs[0]
	a, b = e.Members[0].Disk, e.Members[1].Disk
	l.mark(MarkDown, b)
	l.step(t, l.inputs(0))
	l.now += DegradedRefillAfter
	l.step(t, l.inputs(0))
	ms := l.pools().PGs[0].Members
	if len(ms) != 3 || !ms[2].Leaving || ms[2].Disk != b || ms[2].Mark != MarkDown {
		t.Fatalf("after the refill of %d: %v", b, ms)
	}
	return l, a, b, ms[1].Disk
}

// A member merely down is never deleted: it leaves beside its replacement however long it is down, and goes on the recovered report for the current interval or when its disk leaves the pool.
func TestARefilledMemberLeaves(t *testing.T) {
	l, a, b, c := leavingPG(t)
	l.now += 60 * minute
	l.step(t, l.inputs(0))
	if got := disksOf(&l.pools().PGs[0]); !slices.Equal(got, []uint32{a, c, b}) {
		t.Fatalf("an hour on: %v", got)
	}
	in := l.inputs(0)
	in.Recovered = []PGInterval{{PG: core.PGID{Pool: l.pools().ID}, Interval: l.pools().PGs[0].Interval}}
	l.step(t, in)
	if got := disksOf(&l.pools().PGs[0]); !slices.Equal(got, []uint32{a, c}) {
		t.Fatalf("after the recovered report: %v", got)
	}

	l, a, b, c = leavingPG(t)
	l.remove(b)
	l.step(t, l.inputs(0))
	if got := disksOf(&l.pools().PGs[0]); !slices.Equal(got, []uint32{a, c}) {
		t.Fatalf("after its disk left the pool: %v", got)
	}
}

// A second member missing while one leaves is refilled the same way, so a PG holds as many leaving members as went missing; each goes when its own disk leaves the pool, the other staying a source.
func TestASecondMissingMemberLeavesToo(t *testing.T) {
	second := func(t *testing.T) (*layout, uint32, uint32, uint32) {
		l, a, b, c := leavingPG(t)
		l.mark(MarkDown, a)
		l.step(t, l.inputs(0))
		l.now += RefillAfter
		l.step(t, l.inputs(0))
		e := l.pools().PGs[0]
		if len(e.Members) != 4 || leavingIn(e.Members) != 2 || e.Members[0].Disk != c || !e.Members[1].Leaving || e.Members[1].Disk != b || !e.Members[3].Leaving || e.Members[3].Disk != a {
			t.Fatalf("after the second refill: %v", e.Members)
		}
		return l, a, b, c
	}
	l, a, b, c := second(t)
	l.remove(b)
	l.step(t, l.inputs(0))
	e := l.pools().PGs[0]
	if len(e.Members) != 3 || e.Members[0].Disk != c || e.Members[2].Disk != a || !e.Members[2].Leaving {
		t.Fatalf("first leaving disk left the pool: %v", e.Members)
	}
	l, a, b, c = second(t)
	l.remove(a)
	l.step(t, l.inputs(0))
	e = l.pools().PGs[0]
	if len(e.Members) != 3 || e.Members[0].Disk != c || e.Members[1].Disk != b || !e.Members[1].Leaving {
		t.Fatalf("second leaving disk left the pool: %v", e.Members)
	}
}

// Refills widen a PG up to maxMembers; a member missing past that stays an ordinary member until a report or a lost disk makes room.
func TestRefillStopsAtMaxMembers(t *testing.T) {
	l := placed(t, nodesOf(rep(3, 1), 12, 1, 2))
	for range 7 {
		ms := l.pools().PGs[0].Members
		l.mark(MarkDown, ms[slices.IndexFunc(ms, func(m Member) bool { return !m.Leaving && m.Mark == MarkUp })].Disk)
		l.step(t, l.inputs(0))
		l.now += RefillAfter
		l.step(t, l.inputs(0))
	}
	if ms := l.pools().PGs[0].Members; len(ms) != maxMembers || leavingIn(ms) != maxMembers-3 {
		t.Fatalf("members %v", ms)
	}
}

// refillRun is a PG of replicas copies on disks disks holding X, acknowledged, with recovery going.
func refillRun(t *testing.T, replicas, minLive, disks int, plant func(*authority), name string) (r *soleRun, ch core.ChunkID, v uint64) {
	return refillRunOn(t, replicas, minLive, disks, plant, name, false)
}

// refillRunOn is refillRun, on the real control plane if real.
func refillRunOn(t *testing.T, replicas, minLive, disks int, plant func(*authority), name string, real bool) (r *soleRun, ch core.ChunkID, v uint64) {
	r = newSoleRunOn(t, replicas, minLive, disks, real)
	if plant != nil {
		plant(r.a)
		r.c.planted = true
	}
	if name != "" {
		r.c.conformBegin()
	}
	ch = chunkIn(pg0, 1, 0)
	id := r.c.write(pg0, ch, 0, bytes.Repeat([]byte{0x11}, core.BlockSize))
	r.c.until(id)
	v = r.c.cl.replies[id].Version
	r.acked[ch] = v
	r.c.settle()
	return r, ch, v
}

func (r *soleRun) recovery(on bool) {
	for n := range r.c.reps {
		r.c.reps[n].plant.noRecovery = !on
	}
}

// loneWriteOK answers write id OK on one clean copy, as a member in maintenance also lets a pool answer it, though the primary
// holds a write to a chunk with fewer than min_live members that can serve it: noDegradedHold, set for the write alone.
func (r *soleRun) loneWriteOK(id core.RequestID, d core.Tick) (Response, bool) {
	for n := range r.c.reps {
		r.c.reps[n].plant.noDegradedHold = true
	}
	defer func() {
		for n := range r.c.reps {
			r.c.reps[n].plant.noDegradedHold = false
		}
	}()
	return r.answered(id, d)
}

// declare has an operator declare disk lost, as the record takes it.
func (r *soleRun) declare(t *testing.T, disk uint32) {
	t.Helper()
	if err := r.a.rec.Lost(disk); err != nil {
		t.Fatal(err)
	}
	if r.c.declared == nil {
		r.c.declared = map[uint32]bool{}
	}
	r.c.declared[disk] = true
	if r.c.conforming {
		r.c.s.Node(r.c.client.Node).Output(r.c.client, trace.Record{Name: trace.OutLost, Fields: [trace.MaxFields]uint64{uint64(disk)}})
	}
}

// lost has an operator declare disk lost, as the record or the real control plane takes it, which may refuse it.
func (r *soleRun) lost(disk uint32) error {
	if r.a.cp == nil {
		return r.a.rec.Lost(disk)
	}
	now, raw := r.a.now()
	if err := r.a.cp.Lost(now, disk); err != nil {
		return err
	}
	r.a.cp.Commit(now, raw)
	r.publish()
	return nil
}

// giveUp has an operator give up PG 0's current interval through the authority, as the leader checks it from the disk
// record and the primary's report the watch heard, and publishes the table that commits it. The real control plane
// checks it from its own record and the reports it heard, against the table it committed last.
func (r *soleRun) giveUp() error {
	if r.a.cp != nil {
		r.publish()
		e := r.c.table.Entry(pg0)
		now, raw := r.a.now()
		if err := r.a.cp.GiveUp(now, pg0, e.Interval); err != nil {
			return err
		}
		r.a.cp.Commit(now, raw)
		t, _ := r.a.cp.Table()
		if gs := t.Entry(pg0).GiveUps; len(gs) > len(e.GiveUps) && r.lostErr == nil {
			r.lostErr = r.onlyLost(e, PGGiveUp{PG: pg0, GiveUp: gs[len(gs)-1]})
		}
		r.publish()
		return nil
	}
	gone := func(d uint32) bool {
		return slices.ContainsFunc(r.a.rec.Disks(), func(x RecordedDisk) bool { return x.ID == d && x.Gone })
	}
	e := r.c.table.Entry(pg0)
	g, err := checkGiveUp(pg0, e, gone, r.w.Lead(&r.c.table, pg0), r.a.plant)
	if err != nil {
		return err
	}
	if r.lostErr == nil {
		r.lostErr = r.onlyLost(e, g)
	}
	r.a.giveUps = append(r.a.giveUps, g)
	r.publish()
	return nil
}

// onlyLost reports, as g commits on e, a disk neither declared lost nor removed that holds an acknowledged version of a
// chunk of the PG, one no earlier give-up covers, and is no up member of e, or can serve such a chunk g drops, as the
// model's property 23. A disk holds a version its index has, current or whole, and any as new as the newest acknowledged.
func (r *soleRun) onlyLost(e *PGEntry, g PGGiveUp) error {
	acked := map[core.ChunkID][]uint64{}
	for ch, v := range r.acked {
		acked[ch] = append(acked[ch], v)
	}
	for id, rp := range r.c.cl.replies {
		if ch, ok := r.c.updated[id]; ok && rp.Status == StatusOK && rp.Version != 0 {
			acked[ch] = append(acked[ch], rp.Version)
		}
	}
	for ch, vs := range acked {
		vs = slices.DeleteFunc(vs, func(v uint64) bool {
			return slices.ContainsFunc(e.GiveUps, func(x GiveUp) bool { return x.Interval >= intervalOf(v) && (x.All || slices.Contains(x.Chunks, ch)) })
		})
		if len(vs) == 0 {
			continue
		}
		newest := slices.Max(vs)
		drops := g.Drop && (g.All || slices.Contains(g.Chunks, ch))
		for n := range r.c.reps {
			d, idx := r.c.ids[n], r.c.reps[n].Store().Index()
			if r.c.declared[d] || idx == nil || r.removed(d) {
				continue
			}
			x, _ := idx.Chunk(testPool, ch)
			holds := x.Version >= newest || slices.Contains(vs, x.Version) || slices.Contains(vs, x.Whole)
			if holds && !slices.ContainsFunc(e.Members, func(m Member) bool { return m.Disk == d && m.Mark == MarkUp }) {
				return fmt.Errorf("giving up %d: %#x of %v is on disk %d, no up member of %v", g.Interval, x.Version, ch, d, e.Members)
			}
			if drops && x.ListedIn == 0 && (x.Whole >= newest || slices.Contains(vs, x.Whole)) {
				return fmt.Errorf("giving up %d drops %v, which disk %d can serve at %#x", g.Interval, ch, d, x.Whole)
			}
		}
	}
	return nil
}

// repaired fails unless the PG ended on width members none leaving, each holding version v of ch, and the leaving disks went.
func (r *soleRun) repaired(t *testing.T, width int, ch core.ChunkID, v uint64) {
	t.Helper()
	ms := r.members()
	if len(ms) != width || leavingIn(ms) != 0 || len(r.holders(ch, v)) != width {
		t.Fatalf("members %v, holders of X %v, found %v", ms, r.holders(ch, v), r.c.found)
	}
}

// secondFailures are the ways a second disk goes around a first's refill, on a PG of three copies: during the copy, together, or the refill member itself.
var secondFailures = map[string]func(r *soleRun){
	"during the copy": func(r *soleRun) {
		r.recovery(false)
		ms := r.members()
		r.lose(ms[len(ms)-1].Disk)
		r.tick(RefillAfter + 10_000_000)
		r.lose(ms[len(ms)-2].Disk)
		r.recovery(true)
	},
	"together": func(r *soleRun) {
		ms := r.members()
		r.lose(ms[len(ms)-1].Disk)
		r.lose(ms[len(ms)-2].Disk)
	},
	"the refill member": func(r *soleRun) {
		r.recovery(false)
		r.lose(r.members()[len(r.members())-1].Disk)
		r.tick(RefillAfter + 10_000_000)
		r.lose(r.members()[len(r.members())-2].Disk)
		r.recovery(true)
	},
}

// A second disk lost while a first is refilled, or the refill member lost, or both lost together: repair finishes, to three copies, with no disk returning.
func TestASecondFailureFinishesRepair(t *testing.T) {
	t.Parallel()
	for name, run := range secondFailures {
		t.Run(name, func(t *testing.T) {
			r, ch, v := refillRun(t, 3, 2, 6, nil, "")
			run(r)
			r.tick(RefillAfter + 30_000_000)
			r.repaired(t, 3, ch, v)
		})
	}
}

// A drain goes on when another member dies during it: it does not wait for the dead disk to return.
func TestADrainFinishesPastAFailure(t *testing.T) {
	t.Parallel()
	r, ch, v := refillRun(t, 3, 2, 6, nil, "")
	r.a.moves = true
	ms := r.members()
	a, b := ms[0].Disk, ms[2].Disk
	r.recovery(false)
	r.a.drain[a] = true
	r.tick(10_000_000)
	r.lose(b)
	r.recovery(true)
	r.tick(RefillAfter + 30_000_000)
	r.repaired(t, 3, ch, v)
	if slices.ContainsFunc(r.members(), func(m Member) bool { return m.Disk == a || m.Disk == b }) {
		t.Fatalf("members %v kept a disk of %d, %d", r.members(), a, b)
	}
}

// A leaving member with no room in its domain does not hold up the refill of another member.
func TestALeavingMemberWithNoRoomLetsARefillPass(t *testing.T) {
	p := rep(2, 1)
	p.MinLive = 2
	l := placed(t, nodesOf(p, 4, 2, 2))
	e := &l.pools().PGs[0]
	a, b := e.Members[0].Disk, e.Members[1].Disk
	c := l.onNode(l.disk(a).Node)[0]
	if c == a {
		c = l.onNode(l.disk(a).Node)[1]
	}
	e.Members = []Member{{Disk: a, Leaving: true}, {Disk: b}, {Disk: c}}
	l.mark(MarkDown, b)
	l.step(t, l.inputs(0))
	l.now += RefillAfter
	l.step(t, l.inputs(0))
	if ms := l.pools().PGs[0].Members; len(ms) != 4 || leavingIn(ms) != 2 || !slices.ContainsFunc(ms, func(m Member) bool { return m.Disk == a && m.Leaving }) {
		t.Fatalf("members %v", ms)
	}
}

// Rep2 with both old disks gone before the copy: new writes are answered within a minute or two, X stays unfound while the disks may return, and a returning disk heals it.
func TestRep2ServesPastTwoFailures(t *testing.T) {
	t.Parallel()
	r, ch, v := refillRun(t, 2, 2, 5, nil, "")
	r.recovery(false)
	ms := r.members()
	d1, d2 := ms[0].Disk, ms[1].Disk
	r.lose(d2)
	r.tick(RefillAfter + 10_000_000)
	r.lose(d1)
	r.recovery(true)
	for n := uint32(0); ; n++ {
		if rp, ok := r.answered(r.c.write(pg0, chunkIn(pg0, 2, n), 0, bytes.Repeat([]byte{0x22}, core.BlockSize)), 3_000_000); ok && rp.Status == StatusOK {
			break
		}
		if n == 40 {
			t.Fatalf("no new write answered in two minutes, members %v", r.members())
		}
		r.tick(2_000_000)
	}
	if rp, _ := r.read(ch); rp.Status != StatusUnfound {
		t.Fatalf("X read %+v, members %v", rp, r.members())
	}
	if ms = r.members(); len(ms) != 4 || leavingIn(ms) != 2 {
		t.Fatalf("members %v", ms)
	}
	r.back(d1)
	r.tick(30_000_000)
	r.repaired(t, 2, ch, v)
}

// lostRun has both old disks of a rep2 pool refilled, recovery off, with Y acknowledged on both before the second goes, and declares the second lost, so that the first holds Y alone. Under plant, if any, it keeps its conformance trace if named, and returns what the simulator's invariants find.
func lostRun(t *testing.T, plant func(*authority), name string) error {
	r, ch, _ := refillRun(t, 2, 2, 5, plant, name)
	c := r.c
	ms := r.members()
	d1, d2 := ms[0].Disk, ms[1].Disk
	r.recovery(false)
	rp, ok := r.answered(c.write(pg0, ch, 0, bytes.Repeat([]byte{0x22}, core.BlockSize)), 5_000_000)
	if !ok || rp.Status != StatusOK {
		t.Fatalf("Y answered %+v, %v, members %v", rp, ok, r.members())
	}
	r.acked[ch] = rp.Version
	r.lose(d2)
	r.tick(DegradedRefillAfter + 2_000_000)
	r.lose(d1)
	r.tick(DegradedRefillAfter + 2_000_000)
	r.declare(t, d2)
	r.tick(2_000_000)
	if c.found != nil {
		return c.found
	}
	ms = r.members()
	if len(ms) != 3 || !slices.ContainsFunc(ms, func(m Member) bool { return m.Disk == d1 && m.Leaving }) || slices.ContainsFunc(ms, func(m Member) bool { return m.Disk == d2 }) {
		t.Fatalf("after disk %d was declared lost: members %v", d2, ms)
	}
	r.back(d1)
	r.recovery(true)
	r.tick(10_000_000)
	r.repaired(t, 2, ch, rp.Version)
	if name != "" {
		conformWrite(t, name, c)
	}
	return nil
}

// A disk declared lost goes with its leaving member at once; the other leaving member stays the source it is, and heals the PG when it returns.
func TestADiskDeclaredLostLeavesThePool(t *testing.T) {
	t.Parallel()
	if err := lostRun(t, nil, ""); err != nil {
		t.Fatal(err)
	}
}

// With dropAllLeaving, one leaving disk declared lost takes the other leaving member too: Y stays on a disk no member, with nothing lost but the first disk.
func TestDropAllLeavingStrandsAWrite(t *testing.T) {
	t.Parallel()
	err := lostRun(t, func(a *authority) { a.plant.dropAllLeaving = true }, "")
	if err == nil || !strings.Contains(err.Error(), invStranded) {
		t.Fatalf("found %v", err)
	}
}

// Both old disks lost together and declared lost: no interval activated since they went, and peering still needs an answer from the last activated one, so the PG stays stopped with its members refilled, and the pool reports it Stuck and Blocked, its count unknown and no candidate left to return, until given up: its peering then skips the lost intervals and it takes writes again.
func TestTwoDisksLostTogetherStayStopped(t *testing.T) {
	t.Parallel()
	r, ch := twoLost(t)
	if ms := r.members(); len(ms) != 2 || leavingIn(ms) != 0 {
		t.Fatalf("members %v", ms)
	}
	if want := []BlockedPG{{Stopped: true}}; !slices.Equal(r.cond.Stuck, []uint32{0}) || !reflect.DeepEqual(r.cond.Blocked, want) {
		t.Fatalf("Stuck %v, Blocked %+v, want PG 0 stopped with no candidate", r.cond.Stuck, r.cond.Blocked)
	}
	if rp, _ := r.read(ch); rp.Status != StatusRefused {
		t.Fatalf("X read %+v", rp)
	}
	if rp, ok := r.answered(r.c.write(pg0, chunkIn(pg0, 2, 0), 0, bytes.Repeat([]byte{0x22}, core.BlockSize)), 5_000_000); ok {
		t.Fatalf("a new write answered %+v", rp)
	}
	giveUpAndWrite(t, r, ch, false)
}

// twoLost has both disks of a rep2 pool holding X lost together and declared lost, which leaves PG 0 stopped.
func twoLost(t *testing.T) (*soleRun, core.ChunkID) {
	r, ch, _ := refillRun(t, 2, 2, 5, nil, "")
	r.watch()
	ms := r.members()
	d1, d2 := ms[0].Disk, ms[1].Disk
	r.lose(d1)
	r.lose(d2)
	r.tick(DegradedRefillAfter + 5_000_000)
	r.declare(t, d1)
	r.declare(t, d2)
	r.tick(120_000_000)
	return r, ch
}

// Peering of a PG given up still reaches the intervals since: Z, acknowledged on member B alone while A was in maintenance,
// is kept when A leads with B in maintenance. With skipPastGiveUp, A's peering skips B's interval and Z reads back lost.
func TestPeeringPastAGiveUpKeepsLaterWrites(t *testing.T) {
	t.Parallel()
	for _, plant := range []bool{false, true} {
		r, ch := twoLost(t)
		giveUpAndWrite(t, r, ch, false)
		plantAll(r.c, func(p *replicaPlants) { p.skipPastGiveUp = plant })
		r.c.planted = plant
		ms := r.members()
		a, b := ms[0].Disk, ms[1].Disk
		r.lose(a)
		r.a.maint = map[uint32]bool{a: true}
		r.tick(2_000_000)
		z := bytes.Repeat([]byte{0x44}, core.BlockSize)
		if rp, ok := r.answered(r.c.write(pg0, ch, 0, z), 10_000_000); !ok || rp.Status != StatusOK {
			t.Fatalf("Z with %d in maintenance answered %+v, %v", a, rp, ok)
		}
		r.back(a)
		r.lose(b)
		r.a.maint = map[uint32]bool{b: true}
		r.tick(2_000_000)
		rp, got := r.read(ch)
		if lost := rp.Status == StatusOK && got[0] != 0x44; lost != plant {
			t.Fatalf("skipPastGiveUp %v: with %d in maintenance, Z reads %+v %#x", plant, b, rp, got)
		}
		if plant {
			continue
		}
		r.back(b)
		r.a.maint = nil
		r.tick(2_000_000)
		if rp, got := r.read(ch); rp.Status != StatusOK || got[0] != 0x44 {
			t.Fatalf("with %d back, Z reads %+v %#x", b, rp, got)
		}
	}
}

// A give-up commits only where something is lost: with nothing unfound (found), with a member down whose disk may return
// (candidate), or on an interval that has not activated while its peering reaches every interval it needs (not stopped),
// it is refused. Planted, each commits and gives up X, which a disk left holds.
func TestPlantedGiveUpBugsLoseWrites(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		plant   func(*placementPlants)
		refused error
		run     func(t *testing.T, plant func(*authority)) (*soleRun, error)
	}{
		{"found", func(p *placementPlants) { p.giveUpFound = true }, ErrNothingLost, giveUpFound},
		{"candidate", func(p *placementPlants) { p.giveUpWithCandidate = true }, ErrGiveUpCandidate, giveUpWithCandidate},
		{"not stopped", func(p *placementPlants) { p.giveUpNotStopped = true }, ErrNothingLost, giveUpNotStopped},
	} {
		if _, err := tc.run(t, nil); err != tc.refused {
			t.Fatalf("%s: give-up returned %v, want %v", tc.name, err, tc.refused)
		}
		r, err := tc.run(t, func(a *authority) { tc.plant(&a.plant) })
		if err != nil {
			t.Fatalf("%s planted: give-up returned %v", tc.name, err)
		}
		r.tick(1_000_000)
		if r.c.found == nil || !strings.Contains(r.c.found.Error(), invOnlyLost) {
			t.Fatalf("%s planted: found %v", tc.name, r.c.found)
		}
	}
}

// giveUpFound gives up PG 0 with X on both members and nothing unfound.
func giveUpFound(t *testing.T, plant func(*authority)) (*soleRun, error) {
	r, _, _ := refillRun(t, 2, 2, 5, plant, "")
	r.watch()
	r.tick(2_000_000)
	return r, r.giveUp()
}

// giveUpWithCandidate gives up PG 0 with X unfound on its refilled members, while both old disks holding X are down, not declared lost.
func giveUpWithCandidate(t *testing.T, plant func(*authority)) (*soleRun, error) {
	r, _, _ := refillRun(t, 2, 2, 5, plant, "")
	r.watch()
	r.recovery(false)
	ms := r.members()
	r.lose(ms[1].Disk)
	r.tick(DegradedRefillAfter + 2_000_000)
	r.lose(ms[0].Disk)
	r.recovery(true)
	r.tick(DegradedRefillAfter + 2_000_000)
	return r, r.giveUp()
}

// giveUpNotStopped gives up PG 0 as an operator's edit replaces a member holding X, before the new interval activates.
func giveUpNotStopped(t *testing.T, plant func(*authority)) (*soleRun, error) {
	r, _, _ := refillRun(t, 2, 2, 5, plant, "")
	r.watch()
	r.tick(2_000_000)
	ms := r.members()
	d := uint32(1)
	for slices.ContainsFunc(ms, func(m Member) bool { return m.Disk == d }) {
		d++
	}
	r.a.edits = []Edit{{PG: pg0, Disks: []uint32{ms[0].Disk, d}}}
	r.publish()
	return r, r.giveUp()
}

// giveUpAndWrite gives up PG 0 through the authority, which the PG then peers past, and writes ch's second block, which
// reads back, after its first as zeros if dropped.
func giveUpAndWrite(t *testing.T, r *soleRun, ch core.ChunkID, dropped bool) {
	t.Helper()
	k := r.c.table.Entry(pg0).Interval
	if err := r.giveUp(); err != nil {
		t.Fatal(err)
	}
	if e := r.c.table.Entry(pg0); e.Interval != k+1 || e.givenUp() != k {
		t.Fatalf("after the give-up of %d: %+v", k, e)
	}
	data := bytes.Repeat([]byte{0x33}, core.BlockSize)
	if rp, ok := r.answered(r.c.write(pg0, ch, core.BlockSize, data), 10_000_000); !ok || rp.Status != StatusOK {
		t.Fatalf("a write after the give-up answered %+v, %v", rp, ok)
	}
	rp, got := r.readLen(ch, 2*core.BlockSize)
	if rp.Status != StatusOK || !bytes.Equal(got[core.BlockSize:], data) || dropped && !bytes.Equal(got[:core.BlockSize], make([]byte, core.BlockSize)) {
		t.Fatalf("read after the give-up %+v", rp)
	}
}

// Both old disks declared lost: repair ends with the chunk they alone held unfound, which keeps the PG from recovering, so the pool reports it Stuck and Blocked with the count and no candidate left to return, and the PG serves the rest. Given up, the chunk is dropped, takes a write as an empty chunk, and keeps it when its members restart with the give-up in their first table.
func TestAChunkOnlyLostDisksHeldStaysUnfound(t *testing.T) {
	t.Parallel()
	r, ch, _ := refillRun(t, 2, 2, 5, nil, "")
	r.watch()
	r.recovery(false)
	ms := r.members()
	d1, d2 := ms[0].Disk, ms[1].Disk
	r.lose(d2)
	r.tick(DegradedRefillAfter + 2_000_000)
	r.lose(d1)
	r.recovery(true)
	r.tick(DegradedRefillAfter + 2_000_000)
	r.declare(t, d1)
	r.declare(t, d2)
	r.tick(10_000_000)
	if ms = r.members(); len(ms) != 2 || leavingIn(ms) != 0 {
		t.Fatalf("members %v", ms)
	}
	if b := r.cond.Blocked; !slices.Equal(r.cond.Stuck, []uint32{0}) || len(b) != 1 || b[0].PG != 0 || b[0].Unfound != 1 || b[0].Stopped || len(b[0].Candidates) != 0 {
		t.Fatalf("Stuck %v, Blocked %+v, want PG 0 stuck with 1 unfound and no candidate", r.cond.Stuck, r.cond.Blocked)
	}
	if rp, _ := r.read(ch); rp.Status != StatusUnfound {
		t.Fatalf("X read %+v", rp)
	}
	if rp, ok := r.answered(r.c.write(pg0, chunkIn(pg0, 1, 1), 0, bytes.Repeat([]byte{0x22}, core.BlockSize)), 5_000_000); !ok || rp.Status != StatusOK {
		t.Fatalf("a new write answered %+v, %v", rp, ok)
	}
	if rp, ok := r.answered(r.c.write(pg0, ch, 0, bytes.Repeat([]byte{0x22}, core.BlockSize)), 5_000_000); !ok || rp.Status != StatusUnfound {
		t.Fatalf("a write of the unfound chunk answered %+v, %v", rp, ok)
	}
	giveUpAndWrite(t, r, ch, true)
	for _, m := range r.members() {
		n := uint32(r.c.node(m.Disk))
		r.c.s.CrashRandom(n)
		r.c.s.Restart(n)
	}
	r.tick(10_000_000)
	if rp, got := r.readLen(ch, 2*core.BlockSize); rp.Status != StatusOK || got[core.BlockSize] != 0x33 {
		t.Fatalf("after the members restarted, the write since the give-up reads %+v", rp)
	}
}

// A primary refilled while down comes back behind the others: the member that took over keeps leading and serving.
func TestARefilledPrimaryReturnsBehindTheOthers(t *testing.T) {
	t.Parallel()
	r, ch, v := refillRun(t, 3, 2, 6, nil, "")
	p := r.members()[0].Disk
	r.recovery(false)
	r.lose(p)
	r.tick(RefillAfter + 5_000_000)
	_, e := r.c.table.entry(pg0)
	took, _ := e.primary()
	r.back(p)
	r.publish()
	_, e = r.c.table.entry(pg0)
	if d, _ := e.primary(); d != took || d == p {
		t.Fatalf("primary %d with %d back, %d before, members %v", d, p, took, e.Members)
	}
	start := r.c.s.Time()
	for {
		rp, _ := r.read(ch)
		if rp.Status == StatusOK {
			t.Logf("X reads %d us after the return", r.c.s.Time()-start)
			break
		}
		if r.c.s.Time()-start > 15_000_000 {
			t.Fatalf("X read %+v, members %v", rp, e.Members)
		}
		r.tick(500_000)
	}
	r.recovery(true)
	r.tick(10_000_000)
	r.repaired(t, 3, ch, v)
}

// A leaving member that is up takes the place of a member merely down, which leaves in turn: the PG keeps it as a source, one member wider, until the recovered report.
func TestStayKeepsTheMissingMember(t *testing.T) {
	l, a, b, c := leavingPG(t)
	l.mark(MarkDown, a)
	l.mark(MarkUp, b)
	l.step(t, l.inputs(0))
	l.now += RefillAfter
	l.step(t, l.inputs(0))
	ms := l.pools().PGs[0].Members
	if len(ms) != 3 || ms[0].Disk != c || ms[1].Disk != b || ms[1].Leaving || ms[2].Disk != a || !ms[2].Leaving {
		t.Fatalf("members %v", ms)
	}
}

// A member back from a short outage lacks the writes it missed: with recovery held, its primary
// reports them as copies lacking and the PG goes Stuck; once recovery copies them the count falls
// and Stuck clears.
func TestCopiesLackingFallAndClearStuck(t *testing.T) {
	t.Parallel()
	r, _, _ := refillRun(t, 2, 1, 5, nil, "")
	r.watch()
	d2 := r.members()[1].Disk
	r.recovery(false)
	r.lose(d2)
	r.tick(2_000_000)
	for i := range uint32(3) {
		r.c.until(r.c.write(pg0, chunkIn(pg0, 1, 1+i), 0, bytes.Repeat([]byte{0x22}, core.BlockSize)))
	}
	r.back(d2)
	r.tick(StuckAfter + 2_000_000)
	if l := r.w.pgs[0].lead; !l.Active || l.Lacking != 3 || !slices.Equal(r.cond.Stuck, []uint32{0}) {
		t.Fatalf("with recovery held: report %+v, Stuck %v, want 3 copies lacking and PG 0 Stuck", l, r.cond.Stuck)
	}
	r.recovery(true)
	r.tick(10_000_000)
	if l := r.w.pgs[0].lead; l.Lacking != 0 || len(r.cond.Stuck) != 0 {
		t.Fatalf("once recovery copied: report %+v, Stuck %v", l, r.cond.Stuck)
	}
}

// The two old disks of a rep2 pool out of reach with the PG still serving, by a min_live of 1: X, whole on both, reads unfound, and the pool names both as candidates, the leaving one too, for an operator to bring back. With min_live 2 the PG stops instead, its count unknown, and names them once stuck.
func TestABlockedPGNamesItsDisks(t *testing.T) {
	t.Parallel()
	for _, minLive := range []int{1, 2} {
		r := newSoleRun(t, 2, minLive, 5)
		r.watch()
		c := r.c
		ch := chunkIn(pg0, 1, 0)
		c.until(c.write(pg0, ch, 0, bytes.Repeat([]byte{0x11}, core.BlockSize)))
		c.settle()
		ms := r.members()
		d1, d2 := ms[0].Disk, ms[1].Disk
		for n := range c.reps {
			c.reps[n].plant.noRecovery = true
		}
		r.lose(d2)
		r.tick(RefillAfter + 2_000_000)
		r.lose(d1)
		r.tick(10_000_000)
		want, wantStopped, status := uint32(1), false, StatusUnfound
		if minLive == 2 {
			want, wantStopped, status = 0, true, StatusRefused
		}
		if rp, _ := r.read(ch); rp.Status != status {
			t.Fatalf("min_live %d: X read %+v, members %v", minLive, rp, r.members())
		}
		if cond := r.cond; len(cond.Blocked) != 1 || cond.Blocked[0].Unfound != want || cond.Blocked[0].Stopped != wantStopped || !slices.Equal(cond.Blocked[0].Candidates, []uint32{d1, d2}) {
			t.Fatalf("min_live %d: %+v with %d and %d down, members %v", minLive, cond, d1, d2, r.members())
		}
	}
}

// A PG's candidates are its members down or in maintenance, none where no disk is left to return, and a disk that left the pool is no member to name.
func TestBlockedNamesItsCandidates(t *testing.T) {
	var c Conditions
	tbl := PoolTable{PGs: []PGEntry{{Members: []Member{{Disk: 1, Mark: MarkDown, Leaving: true}, {Disk: 2}, {Disk: 3, Mark: MarkMaint}}}, {Members: []Member{{Disk: 2}, {Disk: 4}}}}}
	c.Watch(0, []Copying{{PG: 0, Unfound: 2}, {PG: 1, Unfound: 1}}, &tbl)
	if len(c.Blocked) != 2 || !slices.Equal(c.Blocked[0].Candidates, []uint32{1, 3}) || c.Blocked[0].Unfound != 2 || c.Blocked[1].Candidates != nil {
		t.Fatalf("blocked %+v", c.Blocked)
	}
	c.Watch(0, nil, &tbl)
	if len(c.Blocked) != 0 {
		t.Fatalf("blocked %+v with nothing reported", c.Blocked)
	}
}

// A member that holds nothing of a given-up chunk but lists Z, written after the give-up, keeps that listing across a
// restart, whose first table names the give-up again: with every disk that held Z declared lost, Z reads unfound.
func TestARestartKeepsTheListingOfAWriteAfterAGiveUp(t *testing.T) {
	t.Parallel()
	r, ch, _ := refillRun(t, 2, 2, 5, nil, "")
	r.watch()
	r.recovery(false)
	ms := r.members()
	d1, d2 := ms[0].Disk, ms[1].Disk
	r.lose(d2)
	r.tick(DegradedRefillAfter + 2_000_000)
	r.lose(d1)
	r.recovery(true)
	r.tick(DegradedRefillAfter + 2_000_000)
	r.declare(t, d1)
	r.declare(t, d2)
	r.tick(10_000_000)
	if err := r.giveUp(); err != nil {
		t.Fatal(err)
	}
	r.tick(3_000_000)
	ms = r.members()
	a, b := ms[0].Disk, ms[1].Disk
	r.lose(a)
	r.a.maint = map[uint32]bool{a: true}
	r.tick(2_000_000)
	z := bytes.Repeat([]byte{0x44}, core.BlockSize)
	if rp, ok := r.answered(r.c.write(pg0, ch, 0, z), 10_000_000); !ok || rp.Status != StatusOK {
		t.Fatalf("Z answered %+v, %v", rp, ok)
	}
	r.recovery(false)
	r.back(a)
	r.a.maint = nil
	r.tick(3_000_000)
	na := r.c.node(a)
	if x, _ := r.c.reps[na].Store().Index().Chunk(testPool, ch); x.ListedIn == 0 || x.Version != 0 {
		t.Fatalf("disk %d holds %+v, not only a listing of Z", a, x)
	}
	r.lose(b)
	r.tick(2_000_000)
	r.c.s.CrashRandom(uint32(na))
	r.c.s.Restart(uint32(na))
	r.tick(5_000_000)
	if x, _ := r.c.reps[na].Store().Index().Chunk(testPool, ch); x.ListedIn == 0 {
		t.Fatalf("disk %d lost its listing of Z across a restart: %+v", a, x)
	}
	r.declare(t, b)
	r.recovery(true)
	r.tick(DegradedRefillAfter + 10_000_000)
	if rp, _ := r.read(ch); rp.Status == StatusOK {
		t.Fatalf("Z, acknowledged after the give-up and held by no disk left, reads OK, not unfound")
	}
}

// A give-up staged with an edit that replaces every member is left out of that table, so its peering reaches the interval
// that holds Y, a chunk the give-up does not record, and Y reads as written. The record is forced, standing for one
// CheckGiveUp passed the step before.
func TestAGiveUpWithAnEditKeepsTheChunksItDoesNotRecord(t *testing.T) {
	t.Parallel()
	r, x, _ := refillRun(t, 2, 2, 5, nil, "")
	r.tick(2_000_000)
	y := chunkIn(pg0, 1, 1)
	if rp, ok := r.answered(r.c.write(pg0, y, 0, bytes.Repeat([]byte{0x22}, core.BlockSize)), 5_000_000); !ok || rp.Status != StatusOK {
		t.Fatalf("Y answered %+v, %v", rp, ok)
	}
	r.tick(2_000_000)
	ms := r.members()
	var spare []uint32
	for d := uint32(1); d <= 5 && len(spare) < 2; d++ {
		if d != ms[0].Disk && d != ms[1].Disk {
			spare = append(spare, d)
		}
	}
	clear(r.acked)
	r.a.edits = []Edit{{PG: pg0, Disks: spare}}
	k := r.c.table.Entry(pg0).Interval
	r.a.giveUps = []PGGiveUp{{PG: pg0, GiveUp: GiveUp{Interval: k, Drop: true, Chunks: []core.ChunkID{x}}}}
	r.recovery(false)
	r.publish()
	if e := r.c.table.Entry(pg0); len(e.GiveUps) != 0 {
		t.Fatalf("the edit's table records %+v", e.GiveUps)
	}
	r.tick(5_000_000)
	if rp, got := r.read(y); rp.Status == StatusOK && got[0] != 0x22 {
		t.Fatalf("Y reads %#x", got[0])
	}
}

// A rep2 pool of 5 disks takes writes to three chunks while disks, its members more often, are cut off and come back,
// are declared lost, and restart, and recovery stops and starts, and an operator gives up PG 0 at random through the leader's check, which commits only for a stopped or an
// unfound interval: no give-up loses what a disk left holds, and a chunk written since every give-up covering its
// newest acknowledged version never reads as zeros. A run of its own seeds fails if none gives up.
func TestGiveUpsUnderFaultsLoseOnlyWhatIsLost(t *testing.T) {
	t.Parallel()
	var runs, gave int
	seeds.Run(t, 0, 20, func(seed uint64) {
		runs++
		n, err := giveUpRun(t, seed)
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		gave += n
	})
	t.Logf("%d seeds, %d give-ups committed", runs, gave)
	if seeds.Default() && gave == 0 {
		t.Fatalf("none of %d seeds gave up", runs)
	}
}

// Each give-up bug planted in the control plane's check breaks invOnlyLost in the seeded give-up run, at the first of
// seeds 0-39 to break it: giveUpFound at seed 0 (all 40), giveUpWithCandidate at 10 (1 of 40), giveUpNotStopped at 13
// (2 of 40).
func TestPlantedGiveUpBugsBreakTheGiveUpRun(t *testing.T) {
	defer func() { plantGiveUp = placementPlants{} }()
	for _, tc := range []struct {
		name string
		seed uint64
		bug  placementPlants
	}{
		{"found", 0, placementPlants{giveUpFound: true}},
		{"candidate", 10, placementPlants{giveUpWithCandidate: true}},
		{"not stopped", 13, placementPlants{giveUpNotStopped: true}},
	} {
		plantGiveUp = tc.bug
		if _, err := giveUpRun(t, tc.seed); err == nil || !strings.Contains(err.Error(), invOnlyLost) {
			t.Errorf("%s, seed %d: %v", tc.name, tc.seed, err)
		}
	}
}

func giveUpRun(t *testing.T, seed uint64) (int, error) {
	rng := core.NewRand(seed)
	r, _, _ := refillRunOn(t, 2, 2, 5, nil, "", true)
	r.c.planted = true
	chunks := []core.ChunkID{chunkIn(pg0, 1, 0), chunkIn(pg0, 1, 1), chunkIn(pg0, 1, 2)}
	pick := func(ok func(d uint32) bool) uint32 {
		var ds []uint32
		for d := uint32(1); d <= 5; d++ {
			if ok(d) {
				ds = append(ds, d)
			}
		}
		if len(ds) == 0 {
			return 0
		}
		return ds[rng.Below(uint64(len(ds)))]
	}
	gave := 0
	for range 60 {
		switch [...]int{0, 0, 2, 2, 3, 4, 4, 5, 6, 6, 7}[rng.Below(11)] {
		case 0:
			ch := chunks[rng.Below(uint64(len(chunks)))]
			r.answered(r.c.write(pg0, ch, 0, bytes.Repeat([]byte{byte(rng.Range(1, 255))}, core.BlockSize)), 5_000_000)
		case 2:
			member := func(d uint32) bool {
				return slices.ContainsFunc(r.members(), func(m Member) bool { return m.Disk == d })
			}
			if len(r.isolated) < 2 {
				if d := pick(func(d uint32) bool { return !r.isolated[d] && (member(d) || rng.Chance(1, 3)) }); d != 0 {
					r.lose(d)
				}
			}
		case 3:
			if d := pick(func(d uint32) bool { return r.isolated[d] && !r.c.declared[d] }); d != 0 {
				r.back(d)
			}
		case 4:
			if d := pick(func(d uint32) bool { return r.isolated[d] && !r.c.declared[d] }); d != 0 && len(r.c.declared) < 2 && r.lost(d) == nil {
				if r.c.declared == nil {
					r.c.declared = map[uint32]bool{}
				}
				r.c.declared[d] = true
			}
		case 5:
			if d := pick(func(d uint32) bool { return !r.isolated[d] }); d != 0 {
				n := uint32(r.c.node(d))
				r.c.s.CrashRandom(n)
				r.c.s.Restart(n)
			}
		case 6:
			had := len(r.c.table.Entry(pg0).GiveUps)
			if r.giveUp() == nil && len(r.c.table.Entry(pg0).GiveUps) > had {
				gave++
			}
		case 7:
			r.recovery(rng.Chance(1, 2))
		}
		r.tick(core.Tick(rng.Range(1, 70)) * 1_000_000)
	}
	for d := range r.isolated {
		if !r.c.declared[d] {
			r.back(d)
		}
	}
	r.recovery(true)
	r.tick(2 * DegradedRefillAfter)
	if r.c.found != nil {
		return gave, r.c.found
	}
	if err := r.c.inv.Check(); err != nil {
		return gave, err
	}
	e := r.c.table.Entry(pg0)
	newest := map[core.ChunkID]uint64{}
	for id, rp := range r.c.cl.replies {
		if ch, ok := r.c.updated[id]; ok && rp.Status == StatusOK {
			newest[ch] = max(newest[ch], rp.Version)
		}
	}
	for ch, v := range newest {
		if slices.ContainsFunc(e.GiveUps, func(g GiveUp) bool { return g.Interval >= intervalOf(v) && (g.All || slices.Contains(g.Chunks, ch)) }) {
			continue
		}
		if rp, got := r.read(ch); rp.Status == StatusOK && got[0] == 0 {
			return gave, fmt.Errorf("%v, acknowledged at %#x past every give-up of it, reads as zeros", ch, v)
		}
	}
	return gave, nil
}
