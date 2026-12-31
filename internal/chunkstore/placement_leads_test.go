package chunkstore

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"testing"
)

// leads counts the PGs each disk leads, and gives each disk's share: the sum of 1/n over its PGs of n members.
func (l *layout) leads() (led map[uint32]int, share map[uint32]float64) {
	led, share = map[uint32]int{}, map[uint32]float64{}
	for i := range l.pools().PGs {
		e := &l.pools().PGs[i]
		if d, ok := e.primary(); ok {
			led[d]++
		}
		for _, m := range e.Members {
			share[m.Disk] += 1 / float64(len(e.Members))
		}
	}
	return led, share
}

// evenLeads fails unless every disk leads its share of PGs within two.
func (l *layout) evenLeads(t *testing.T, name string) {
	t.Helper()
	led, share := l.leads()
	for d, s := range share {
		if diff := float64(led[d]) - s; diff > 2 || diff < -2 {
			t.Errorf("%s: disk %d leads %d PGs, its share %.1f (all: %v)", name, d, led[d], s, led)
		}
	}
}

func TestANewPoolsLeadsAreEven(t *testing.T) {
	for _, w := range []int{1, 2, 3} {
		for _, n := range []int{1, 2, 3, 4, 5, 6, 7, 9, 12} {
			name := fmt.Sprintf("rep%d on %d disks", w, n)
			l := placed(t, nodesOf(rep(w, 256), n, 1, 8))
			l.evenLeads(t, name)
			if n := l.evened(t); n != 0 {
				t.Errorf("%s: %d leads of a new pool move", name, n)
			}
		}
	}
	placed(t, nodesOf(rep(3, 256), 3, 4, 8)).evenLeads(t, "4 disks a node")
	for name, l := range capacityLayouts() {
		placed(t, l).evenLeads(t, name)
	}
}

// evened steps with every report in and one balance move a table until a table changes nothing, returning the leads handed over; it fails if a table hands over more than leadMoves, or changes anything but the order of members.
func (l *layout) evened(t *testing.T) int {
	t.Helper()
	handed := 0
	for range 1000 {
		in := l.reportAll(1)
		in.Pools[0].Whole = true
		was := l.table
		n := l.step(t, in)
		changed := 0
		for i := range l.pools().PGs {
			b, e := &was.Pools[0].PGs[i], &l.pools().PGs[i]
			if !sameDisks(b.Members, e.Members) || e.Interval == b.Interval && b.Members[0] != e.Members[0] {
				t.Fatalf("PG %d went from %v to %v at interval %d", i, b.Members, e.Members, e.Interval)
			}
			if e.Interval != b.Interval {
				changed++
			}
		}
		if changed != n || n > leadMoves {
			t.Fatalf("a table changed %d PGs and reports %d moves, at most %d allowed", changed, n, leadMoves)
		}
		if n == 0 && l.pools().Recovered() {
			return handed
		}
		handed += n
	}
	t.Fatal("leads still move after 1,000 tables")
	return 0
}

// byDisk orders every PG's members by disk ID, the lowest disk its primary: the start scripted runs name their primary by, and near what pools made before placement spread leads have.
func (t *Table) byDisk() {
	for i := range t.Pools {
		for j := range t.Pools[i].PGs {
			slices.SortFunc(t.Pools[i].PGs[j].Members, func(a, b Member) int { return cmp.Compare(a.Disk, b.Disk) })
		}
	}
}

func TestLeadsOfASettledPoolEvenOut(t *testing.T) {
	layouts := capacityLayouts()
	for _, w := range []int{1, 2, 3} {
		for _, n := range []int{1, 2, 3, 6, 9, 12} {
			layouts[fmt.Sprintf("rep%d on %d disks", w, n)] = nodesOf(rep(w, 256), n, 1, 8)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(layouts)) {
		l := placed(t, layouts[name])
		l.table.byDisk()
		n := l.evened(t)
		if l.pool.Data > 0 {
			if n != 0 {
				t.Errorf("%s: %d leads of an erasure-coded pool moved, whose members' order names their shards", name, n)
			}
			continue
		}
		if n > len(l.pools().PGs) {
			t.Errorf("%s: %d hand-overs for %d PGs", name, n, len(l.pools().PGs))
		}
		l.evenLeads(t, name)
		if n := l.evened(t); n != 0 {
			t.Errorf("%s: %d hand-overs once even", name, n)
		}
	}
}

// A disk added, then lost: each time the leads follow the members it took and gave.
func TestLeadsFollowADiskAddedAndLost(t *testing.T) {
	l := placed(t, nodesOf(rep(3, 256), 3, 1, 8))
	id := l.grow(3, 8, 0)
	l.settle(t)
	l.evened(t)
	l.evenLeads(t, "added")
	if led, _ := l.leads(); led[id] == 0 {
		t.Error("the added disk leads nothing")
	}
	l.remove(id)
	l.settle(t)
	l.evened(t)
	l.evenLeads(t, "lost")
}

// While a disk is down or in maintenance leads stay where the marks put them, and its return alone brings its own back.
func TestLeadsWaitForEveryMember(t *testing.T) {
	for _, m := range []Mark{MarkDown, MarkMaint} {
		l := placed(t, nodesOf(rep(3, 256), 3, 1, 8))
		before, _ := l.leads()
		for _, mark := range []Mark{m, MarkUp} {
			l.mark(mark, 0)
			for range 5 {
				in := l.reportAll(1)
				in.Pools[0].Whole = true
				if n := l.step(t, in); n != 0 {
					t.Fatalf("mark %d: %d moves with disk 0 at mark %d", m, n, mark)
				}
			}
		}
		if after, _ := l.leads(); !maps.Equal(before, after) {
			t.Errorf("mark %d: leads %v, before it %v", m, after, before)
		}
	}
}

// Each of these holds every lead of a pool one disk leads whole.
func TestWhatHoldsLeads(t *testing.T) {
	for name, hold := range map[string]func(l *layout, in *Inputs){
		"a primary has not reported its PG whole": func(_ *layout, in *Inputs) { in.Pools[0].Whole = false },
		"a move is under way elsewhere":           func(_ *layout, in *Inputs) { in.Moves = 0 },
		"a member asks for an interval":           func(l *layout, in *Inputs) { in.Asks = []PGInterval{{pg(7), l.pools().PGs[7].Interval}} },
		"an interval is not recovered":            func(l *layout, in *Inputs) { l.pools().PGs[7].Recovered, in.Recovered = false, nil },
		"a PG is given up": func(l *layout, in *Inputs) {
			in.GiveUps = []PGGiveUp{{pg(7), GiveUp{Interval: l.pools().PGs[7].Interval, All: true}}}
		},
		"a member goes down": func(l *layout, in *Inputs) { l.mark(MarkDown, 2); in.Pools[0].Disks = l.disks },
		"min_live changes":   func(_ *layout, in *Inputs) { in.Pools[0].Pool.MinLive = 2 },
		"the PGs split":      func(_ *layout, in *Inputs) { in.Pools[0].Pool.PGCount *= 2 },
		"every PG is pinned": func(l *layout, _ *Inputs) {
			for i := range l.pools().PGs {
				l.pools().PGs[i].Pinned = true
			}
		},
	} {
		l := placed(t, nodesOf(rep(3, 256), 3, 1, 8))
		l.table.byDisk()
		in := l.reportAll(1)
		in.Pools[0].Whole = true
		hold(l, in)
		l.step(t, in)
		if led, _ := l.leads(); led[0] != len(l.pools().PGs) {
			t.Errorf("%s: a lead moved: %v", name, led)
		}
	}
}

// A table that moves a member hands over no lead, and reports its move.
func TestAMoveGoesBeforeLeads(t *testing.T) {
	l := placed(t, nodesOf(rep(3, 256), 3, 1, 8))
	l.table.byDisk()
	l.grow(3, 8, 0)
	in := l.reportAll(1)
	in.Pools[0].Whole = true
	if n := l.step(t, in); n != 1 || len(l.moving()) != 1 {
		t.Errorf("%d moves reported, PGs %v moving, want one", n, l.moving())
	}
	if led, _ := l.leads(); led[0] != 256 {
		t.Errorf("a lead moved beside a move: %v", led)
	}
}

func TestWholeNeedsEveryPrimarysReport(t *testing.T) {
	l := placed(t, nodesOf(rep(3, 4), 3, 1, 8))
	report := func(change func(*LeadState)) bool {
		var w Watcher
		w.Watch(0, l.pools(), &Conditions{})
		var ls []LeadState
		for i, e := range l.pools().PGs {
			ls = append(ls, LeadState{PG: pg(i), PGCount: 4, Interval: e.Interval, Active: true})
		}
		change(&ls[2])
		w.Hear(&l.table, ls)
		return w.Whole(l.pools())
	}
	if !report(func(*LeadState) {}) {
		t.Error("a pool whose every PG is whole is not")
	}
	for name, change := range map[string]func(*LeadState){
		"unheard":        func(s *LeadState) { s.PG.Pool = 9 },
		"not active":     func(s *LeadState) { s.Active = false },
		"older interval": func(s *LeadState) { s.Interval-- },
		"unfound":        func(s *LeadState) { s.Unfound = 1 },
		"lacking":        func(s *LeadState) { s.Lacking = 1 },
	} {
		if report(change) {
			t.Errorf("%s: the pool is whole", name)
		}
	}
}
