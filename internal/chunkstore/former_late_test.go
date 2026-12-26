package chunkstore

import (
	"os"
	"slices"
	"strings"
	"testing"
)

// lateReport is the activated reports the leader takes with the first loss's ask, between the two asks, and with the second's.
// With hold every copy interval 5 sends its other member is lost, and with stale disk 3 missed the last write, which sourceUnproven
// has interval 5 read there all the same. marks are the disks' marks in the next table, and before runs once the leader computed it.
type lateReport struct {
	first, between, last uint32
	hold, stale          bool
	marks                map[uint32]Mark
	before               func(c unfoundRig, next Table)
}

var lateReports = map[string]lateReport{
	"interval-3-between-asks": {between: 3}, "interval-4-between-asks": {between: 4},
	"interval-3-with-first-ask": {first: 3}, "interval-4-with-second-ask": {last: 4},
}

// lateReportRun moves a PG on disks 2 and 3 from disk 3 to disk 1. Y is acknowledged on all three, and interval 3 goes on without
// disk 3 and recovers. The leader hears that report, and the one that it activated only as x says. Each member then loses Y in
// turn, disk 1 before disk 2 is refilled, and asks for the next interval: 4, then 5. It returns the run in interval 5, and next,
// which publishes the table the leader computes from its inputs and runs until its interval is active.
func lateReportRun(t *testing.T, x lateReport, forget bool) (unfoundRig, func(Inputs) *PGEntry) {
	t.Helper()
	tbl := rtable(1, 2)
	tbl.Pools[0].Replicas = 2
	tbl.Pools[0].PGs[0].Members = []Member{{Disk: 2}, {Disk: 3}}
	c := unfoundRig{rcluster: newRCluster(t, tbl), ch: chunkIn(pg0, 1, 0)}
	c.conformBegin()
	at := func(k uint32) []PGInterval {
		if k == 0 {
			return nil
		}
		return []PGInterval{{pg0, k}}
	}
	next := func(in Inputs) *PGEntry {
		t.Helper()
		pool := PoolInputs{ID: testPool, Pool: Pool{Replicas: 2, MinLive: 2, PGCount: 1}}
		for d := uint32(1); d <= 3; d++ {
			pool.Disks = append(pool.Disks, Disk{ID: d, Node: d, Blocks: tb(1), Drain: d == 3, Mark: x.marks[d]})
		}
		in.Now, in.Pools, in.plant.forgetAtLateReport = c.s.Time(), []PoolInputs{pool}, forget
		n, _, _ := Next(&c.table, &in)
		if x.before != nil {
			x.before(c, n)
		}
		c.publish(n, false)
		for i := 0; i < 1_000_000 && !c.active() && c.step(); i++ {
		}
		e := c.table.Entry(pg0)
		if !c.active() {
			t.Fatalf("interval %d did not activate", e.Interval)
		}
		c.runFor(3 * RetryAfter)
		return e
	}
	recovery := func(on bool) {
		for _, r := range c.reps {
			r.plant.noRecovery = !on
		}
	}
	lose := func(d uint32) {
		c.loseTop(d, c.top(d, c.ch))
		c.restart(d)
	}

	c.untilActive()
	next(Inputs{Moves: 1, Activations: at(1), Recovered: at(1)})
	c.acked(c.ch, 8)
	next(Inputs{Recovered: at(2)})
	if e := next(Inputs{Recovered: at(3)}); e.Interval != 3 || !e.Recovered || len(e.Members) != 2 || !e.Names(3) {
		t.Fatalf("with interval 3 recovered and not known active: %+v", e)
	}
	if x.stale {
		c.plant(func(p *replicaPlants) { p.sourceUnproven = true })
		c.acked(c.ch, 9)
	}
	lose(2)
	recovery(false)
	next(Inputs{Asks: at(3), Activations: at(x.first)})
	lose(1)
	if x.between != 0 {
		next(Inputs{Activations: at(x.between)})
	}
	recovery(true)
	if x.hold {
		c.loseCopies()
	}
	next(Inputs{Asks: at(4), Activations: at(x.last)})
	return c, next
}

// When the late report comes the table still names disk 3, which holds Y alone, so interval 5 reads Y there, and the table forgets
// disk 3 once that interval recovered (#498).
func TestALateActivatedReportForgetsNoDiskTheGroupLeft(t *testing.T) {
	t.Parallel()
	for name, x := range lateReports {
		for _, forget := range []bool{false, true} {
			c, next := lateReportRun(t, x, forget)
			if e := c.table.Entry(pg0); e.Interval != 5 || e.Names(3) == forget {
				t.Errorf("%s, planted %v: the table is %+v", name, forget, e)
			}
			st, b := readBlock(c.rcluster, c.ch)
			if served := st == StatusOK && b[0] == 8; served == forget {
				t.Errorf("%s, planted %v: Y reads as status %v, byte %#x", name, forget, st, b[:min(1, len(b))])
			}
			if forget {
				continue
			}
			c.runFor(3 * RetryAfter)
			if e := next(Inputs{Activations: c.table.Reported(nil, c.activations), Recovered: c.table.Reported(nil, c.recovered)}); !e.Recovered || e.Names(3) {
				t.Errorf("%s: with interval 5 recovered the table is %+v", name, e)
			}
		}
	}
}

// Disk 3 leaves holding X alone, and Y, acknowledged on the two members that stay, is lost by each in turn. The table names disk 3
// throughout, as no interval recovers. X, the newest version on any disk, is not read in Y's place: recovery asks disk 3 for Y. The
// same when disk 3 came back as a member meanwhile, stale, and left again before it was refilled: its own list refuses the read. With
// sourceUnproven, which takes a source at any version, X is served.
func TestAnOlderCopyOnADiskThePGLeftIsNotReadAsTheNewest(t *testing.T) {
	t.Parallel()
	for i := range 6 {
		first, back, planted := uint32(1+i&1), i>>1 == 1, i>>1 == 2
		c := formerLostRig(t)
		c.plant(func(p *replicaPlants) { p.sourceUnproven = planted })
		recovery := func(on bool) {
			for _, r := range c.reps {
				r.plant.noRecovery = !on
			}
		}
		names := func(want ...uint32) {
			t.Helper()
			if _, e := c.table.entry(pg0); !slices.Equal(e.Left, want) {
				t.Fatalf("interval %d has left %v, want %v", e.Interval, e.Left, want)
			}
		}
		k := uint32(2)
		c.withoutDisk3(k)
		names(3)
		c.acked(c.ch, 8)
		x := c.listed(2, c.ch).Whole
		if back {
			recovery(false)
			heldReplyInterval(c.rcluster, 3, Member{Disk: 1}, Member{Disk: 2}, Member{Disk: 3})
			names()
			k = 4
			c.withoutDisk3(k)
			names(3)
		}
		if y := c.listed(int(2-first), c.ch).Whole; y == x || c.listed(2, c.ch).Whole != x {
			t.Fatalf("disk %d holds %v and disk 3 %v", 3-first, y, c.listed(2, c.ch).Whole)
		}
		c.loseBothMembers(k+1, first)
		names(3)
		c.runFor(20 * RetryAfter)
		if st, b := readBlock(c.rcluster, c.ch); !planted && st != StatusUnfound || planted && (st != StatusOK || b[0] != 7) {
			t.Errorf("disk %d lost Y first, disk 3 back meanwhile %v, planted %v: the chunk reads as status %v, byte %#x", first, back, planted, st, b[:min(1, len(b))])
		}
	}
}

// Disk 3 dies for good as it leaves, and disk 4, which missed a write, is refilled only in interval 5. Every table until then names
// disk 3. Each interval activates and takes a write without it, and once the last recovers the table forgets it.
func TestADeadDiskThePGLeftHoldsUpNothing(t *testing.T) {
	t.Parallel()
	c := newUnfoundRig(t, Member{Disk: 1}, Member{Disk: 2}, Member{Disk: 4}, Member{Disk: 3, Leaving: true})
	recovery := func(on bool) {
		for _, r := range c.reps {
			r.plant.noRecovery = !on
		}
	}
	for _, n := range []uint32{0, 1, 3} {
		c.s.Partition(n, 2, false)
	}
	recovery(false)
	for k := uint32(2); k <= 5; k++ {
		disk4 := Member{Disk: 4}
		if k == 2 {
			disk4.Mark = MarkDown
		}
		recovery(k == 5)
		heldReplyInterval(c.rcluster, k, Member{Disk: 1}, Member{Disk: 2}, disk4)
		if _, e := c.table.entry(pg0); !slices.Equal(e.Left, []uint32{3}) {
			t.Fatalf("interval %d has left %v", k, e.Left)
		}
		if k == 2 || k == 5 {
			c.acked(c.ch, byte(6+k))
		}
		if st, b := readBlock(c.rcluster, c.ch); st != StatusOK || b[0] != 8 && k < 5 || b[0] != 11 && k == 5 {
			t.Fatalf("interval %d reads as status %v, byte %#x", k, st, b[:min(1, len(b))])
		}
	}
	c.publish(c.next(func(*Table) {}), true)
	if _, e := c.table.entry(pg0); !e.Recovered || e.Names(3) {
		t.Errorf("once interval 5 recovered the table is %+v", e)
	}
}

// Under CONFORM_PLANTS naming the plant each run's planted trace is kept too, for the spec to reject.
func TestConformScriptedLateReport(t *testing.T) {
	t.Parallel()
	for name, x := range lateReports {
		c, _ := lateReportRun(t, x, false)
		conformWrite(t, "scripted-late-report-"+name, c.rcluster)
		if slices.Contains(strings.Fields(os.Getenv("CONFORM_PLANTS")), "forgetAtLateReport") {
			c, _ := lateReportRun(t, x, true)
			conformWrite(t, "scripted-forget-"+name, c.rcluster)
		}
	}
}

// Disk 9 holds what PG 0 may lack, and only an interval before the last names it. However many intervals start, and through a
// split, a give-up and with the disk dead, the table names it until an interval recovers, once however often, and then no more.
func TestADiskThePGLeftIsNamedUntilAnIntervalRecovers(t *testing.T) {
	var up []Disk
	for d := uint32(1); d <= 3; d++ {
		up = append(up, Disk{ID: d, Node: d, Blocks: tb(1)})
	}
	pool := Pool{Replicas: 3, MinLive: 2, PGCount: 1}
	for name, change := range map[string]func(in *Inputs, e *PGEntry){
		"asks":      func(in *Inputs, e *PGEntry) { in.Asks = []PGInterval{{pg0, e.Interval}} },
		"a split":   func(in *Inputs, _ *PGEntry) { in.Pools[0].Pool.PGCount = 2 },
		"a give-up": func(in *Inputs, e *PGEntry) { in.GiveUps = []PGGiveUp{{pg0, GiveUp{Interval: e.Interval, All: true}}} },
	} {
		for _, dead := range []bool{false, true} {
			in := Inputs{Now: 1, Pools: []PoolInputs{{ID: testPool, Pool: pool, Disks: up}}}
			tbl, _, _ := Next(&Table{}, &in)
			e := tbl.Entry(pg0)
			e.Past = []PastInterval{{Interval: e.Interval, MinLive: 2, Members: []Member{{Disk: 1}, {Disk: 2}, {Disk: 9}}}}
			e.Interval++
			if !dead {
				in.Pools[0].Disks = append(up[:3:3], Disk{ID: 9, Node: 9, Blocks: tb(1), Drain: true})
			}
			step := func(set func(*Inputs, *PGEntry)) {
				in.Asks, in.GiveUps, in.Activations, in.Recovered = nil, nil, nil, nil
				set(&in, tbl.Entry(pg0))
				tbl, _, _ = Next(&tbl, &in)
			}
			step(change)
			for range 20 {
				step(func(in *Inputs, e *PGEntry) {
					in.Asks, in.Activations = []PGInterval{{pg0, e.Interval}}, []PGInterval{{pg0, e.Interval}}
				})
			}
			for i, e := range tbl.Pools[0].PGs {
				if !slices.Equal(e.Left, []uint32{9}) {
					t.Errorf("%s, dead %v: PG %d has left %v", name, dead, i, e.Left)
				}
			}
			step(func(in *Inputs, e *PGEntry) {
				in.Activations, in.Recovered = []PGInterval{{pg0, e.Interval}}, []PGInterval{{pg0, e.Interval}}
			})
			if e := tbl.Entry(pg0); e.Names(9) {
				t.Errorf("%s, dead %v: once recovered the table still names disk 9: %+v", name, dead, e)
			}
			in.Pools = nil
			if step(func(*Inputs, *PGEntry) {}); tbl.Entry(pg0) != nil {
				t.Errorf("%s: the deleted pool keeps an entry", name)
			}
		}
	}
}
