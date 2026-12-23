package node

import (
	"errors"
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

const (
	invKinds    = "no voter's log holds an entry format above the committed format level (KindsWithinLevel)"
	invOld      = "no leader and no node that learned the format level runs a release below it (NoOldRunning)"
	invReads    = "no voter at or above the format level halts at an entry it cannot decode (ReadsOnlyKnown)"
	laterEntry  = 4 // meta's laterFormat, which only a replica of release 2 writes.
	upgradeWait = 60 * Interval
)

// upgradeRun is the nodes run's rolling upgrade from release 1 to 2: its operator restarts a node on the other
// release every second or so among the run's faults, rolling some back, and asks each leader to finalize; once the
// level is 2 it starts a node on release 1 now and then by mistake, which stops, and puts it back.
type upgradeRun struct {
	r   *nodesRun
	rng *core.Rand
	// rel is each node's release at its next boot, runs the one it booted on.
	rel, runs map[uint32]uint32
	// level is the highest level a leader committed, finalAt its raise to 2.
	level   uint32
	finalAt core.Tick
	next    core.Tick
	// working has the operator act; ungated and keepRunning plant the format model's rules out.
	working, ungated, keepRunning bool
	// rollbacks, mistakes, stops and later count what a run did: a node rolled back, one started on release 1
	// after the raise, a process that stopped for it, and steps a voter's log ended in an entry of the later format.
	rollbacks, mistakes, stops, later int
	// nodeStops are the stops of storage nodes.
	nodeStops                int
	kindErr, oldErr, readErr error
}

func newUpgradeRun(t testing.TB, seed uint64) *upgradeRun {
	u := &upgradeRun{rng: core.NewRand(seed ^ 0xf0a7), rel: map[uint32]uint32{}, runs: map[uint32]uint32{}}
	u.r = newNodesRunOf(t, seed, loopPlants{}, runDisk{up: u})
	u.r.planted = u.step
	u.r.inv.Record(invKinds, &u.kindErr)
	u.r.inv.Record(invOld, &u.oldErr)
	u.r.inv.Record(invReads, &u.readErr)
	return u
}

// release is the release node id boots on, none without an upgrade.
func (u *upgradeRun) release(id, none uint32) uint32 {
	if u == nil {
		return none
	}
	u.runs[id] = max(u.rel[id], 1)
	return u.runs[id]
}

// refused reports whether err is voter id's stop for a release below the level, as the upgrade has it stop.
func (u *upgradeRun) refused(id uint32, err error) bool {
	return u != nil && errors.Is(err, meta.ErrOldRelease) && u.runs[id] < 2
}

// each calls f with each node, a voter's or a storage node's index in its slice.
func (u *upgradeRun) each(f func(id uint32)) {
	for id := uint32(firstVoter); id < uint32(firstStore+len(devicesOn)); id++ {
		f(id)
	}
}

// stopped reports whether node id's process stopped for its release, which its restart ends.
func (u *upgradeRun) stopped(id uint32) bool {
	if !u.r.s.Node(id).Up() {
		return false
	}
	if id < firstStore {
		h := u.r.vs[id-firstVoter].h
		return h != nil && errors.Is(h.Err(), meta.ErrOldRelease)
	}
	return errors.Is(u.r.ns[id-firstStore].nl.Err, meta.ErrOldRelease)
}

// step checks the format model's invariants, then has the operator act once due.
func (u *upgradeRun) step() {
	r := u.r
	if l := r.leader(); l >= 0 {
		c := r.vs[l].h.Control()
		if f := c.Format(); f > u.level {
			if u.level = f; f == 2 {
				u.finalAt = r.s.Time()
			}
		}
	}
	u.check()
	switch now := r.s.Time(); {
	case !u.working:
		// A finalize asked for before the operator's last repair may commit after it, and stops a node rolled back meanwhile.
		u.putBack(now + 2*Interval)
	case now >= u.next:
		u.next = now + Interval/2 + core.Tick(u.rng.Below(uint64(2*Interval)))
		u.act(now)
	}
}

func (u *upgradeRun) check() {
	r := u.r
	for i, v := range r.vs {
		id := uint32(i) + firstVoter
		if !r.s.Node(id).Up() || v.h == nil || v.h.Shard() == nil {
			continue
		}
		sh := v.h.Shard()
		if u.ungated {
			sh.PlantWriteUngated()
		}
		if c := v.h.Control(); c != nil && u.runs[id] < c.Format() && v.h.Err() == nil && u.oldErr == nil {
			u.oldErr = fmt.Errorf("at %d voter %d on release %d leads at level %d", r.s.Time(), id, u.runs[id], c.Format())
		}
		if sh.HaltCause() == meta.HaltDecode && u.runs[id] >= u.level && u.readErr == nil {
			u.readErr = fmt.Errorf("at %d voter %d on release %d at level %d halted at entry %d", r.s.Time(), id, u.runs[id], u.level, sh.Halted())
		}
		if f := sh.LastFormat(); f >= laterEntry {
			u.later++
			if u.level < 2 && u.kindErr == nil {
				u.kindErr = fmt.Errorf("at %d voter %d's log ends in an entry of format %d at level %d", r.s.Time(), id, f, u.level)
			}
		}
	}
	for _, sr := range r.ns {
		n := sr.nl.N
		if !r.s.Node(sr.id).Up() || n == nil {
			continue
		}
		n.plant.keepRunning = u.keepRunning
		if n.Format() > u.runs[sr.id] && sr.nl.Err == nil && u.oldErr == nil {
			u.oldErr = fmt.Errorf("at %d node %d on release %d runs at level %d", r.s.Time(), sr.id, u.runs[sr.id], n.Format())
		}
	}
}

// putBack restarts on release 2, by end, a node whose process stopped for its release, and reports whether there was one.
func (u *upgradeRun) putBack(end core.Tick) bool {
	stopped := uint32(0)
	u.each(func(id uint32) {
		if u.stopped(id) {
			stopped = id
		}
	})
	if stopped == 0 {
		return false
	}
	u.stops++
	if stopped >= firstStore {
		u.nodeStops++
	}
	u.rel[stopped] = 2
	u.r.crash(stopped, 100_000+core.Tick(u.rng.Below(uint64(Interval))), end)
	return true
}

// act puts back a stopped node, else asks the leader to finalize, or restarts one node on the other release: a voter
// only while the other two are up.
func (u *upgradeRun) act(now core.Tick) {
	r := u.r
	end := now + 10*Interval
	if u.putBack(end) {
		return
	}
	if u.rng.Chance(1, 4) {
		if l := r.leader(); l >= 0 {
			u.finalize(l)
		}
		return
	}
	// Before the raise one draw in six goes back, or the walk would not get far; after it, half do.
	to := uint32(2)
	if u.rng.Chance(1, 6) || u.level == 2 && u.rng.Chance(1, 2) {
		to = 1
	}
	var ids []uint32
	u.each(func(id uint32) {
		if u.runs[id] != to {
			ids = append(ids, id)
		}
	})
	if len(ids) == 0 {
		return
	}
	id := ids[u.rng.Below(uint64(len(ids)))]
	if id < firstStore {
		for i := range r.vs {
			if n := r.s.Node(uint32(i) + firstVoter); !n.Up() || n.Paused() {
				return
			}
		}
	}
	if !r.s.Node(id).Up() || r.s.Node(id).Paused() {
		return
	}
	switch {
	case to == 2:
	case u.level < 2:
		u.rollbacks++
	default:
		u.mistakes++
	}
	u.rel[id] = to
	r.crash(id, 100_000+core.Tick(u.rng.Below(uint64(Interval))), end)
}

func (u *upgradeRun) finalize(l int) {
	at := core.NodeID{Node: uint32(l) + firstVoter}
	u.r.s.Node(at.Node).Call(at, func(_ *core.Context, acts []core.Action) []core.Action {
		if h := u.r.vs[l].h; h != nil && h.Control() != nil {
			_ = h.Control().Finalize(2, u.runs[at.Node])
		}
		return acts
	})
}

// run is the nodes run with the operator working through each round's faults. Before each heal it puts back every
// node a mistake left on release 1, and before the last round it finishes the upgrade.
func (u *upgradeRun) run() error {
	r := u.r
	if err := r.setup(); err != nil {
		return err
	}
	for i := range runRounds {
		if i == runRounds-1 {
			if err := u.finish(); err != nil {
				return err
			}
		}
		u.working = true
		r.faults()
		u.working = false
		if err := u.repair(func() bool { return u.level < 2 }); err != nil {
			return err
		}
		if err := r.heal(i%2 == 0); err != nil {
			return err
		}
	}
	if err := r.settle(); err != nil {
		return err
	}
	if u.later == 0 {
		return errors.New("settled at level 2, and no voter's log ever ended in the later entry format")
	}
	return nil
}

// finish upgrades every node and finalizes.
func (u *upgradeRun) finish() error {
	r := u.r
	if err := u.repair(func() bool { return false }); err != nil {
		return err
	}
	asked := core.Tick(0)
	if !r.until(upgradeWait, func() bool {
		if l := r.leader(); u.level < 2 && l >= 0 && r.s.Time() >= asked+Interval {
			asked = r.s.Time()
			u.finalize(l)
		}
		return u.level == 2
	}) {
		return errors.Join(errors.New("every node on release 2, and no finalize committed"), r.inv.Check())
	}
	return nil
}

// repair restarts each node on release 1 on release 2, one after another, unless may says it may stay there.
func (u *upgradeRun) repair(may func() bool) error {
	r := u.r
	done := r.until(upgradeWait, func() bool {
		left := false
		u.each(func(id uint32) {
			switch {
			case left || u.runs[id] == 2 && r.s.Node(id).Up() || may() && !u.stopped(id):
			case !r.s.Node(id).Up():
				left, u.rel[id] = true, max(u.rel[id], u.level)
			default:
				left, u.rel[id] = true, 2
				r.crash(id, 100_000, r.s.Time()+Interval)
			}
		})
		return !left
	})
	if !done {
		return errors.Join(errors.New("the operator never got every node onto its release"), r.inv.Check())
	}
	return nil
}

func runUpgrade(t *testing.T, seed uint64, plant func(u *upgradeRun)) (*upgradeRun, error) {
	u := newUpgradeRun(t, seed)
	plant(u)
	err := u.run()
	t.Logf("seed %d: level 2 at %d s of %d, %d rollbacks, %d mistakes, %d stops, %d of storage nodes, a later entry last in a log at %d steps", seed, u.finalAt/1_000_000, u.r.s.Time()/1_000_000, u.rollbacks, u.mistakes, u.stops, u.nodeStops, u.later)
	return u, err
}

// A cluster upgraded a node at a time among crashes, pauses and cuts, some nodes rolled back, finalized, and some
// then started on the older release by mistake, keeps the format model's invariants, and ends settled at level 2 with
// the later entry format written. The run has no metadata group on its storage nodes: what writes there is
// TestADeviceHandsItsShardsTheFormatLevel's.
func TestARollingUpgradeKeepsTheFormatLevel(t *testing.T) {
	var rollbacks, mistakes, stops int
	seeds.Run(t, 0, 4, func(seed uint64) {
		u, err := runUpgrade(t, seed, func(*upgradeRun) {})
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		rollbacks, mistakes, stops = rollbacks+u.rollbacks, mistakes+u.mistakes, stops+u.stops
	})
	t.Logf("%d rollbacks, %d mistakes, %d stops", rollbacks, mistakes, stops)
}

// The format model's neg-write-ungated and neg-keep-running, planted, each break the upgrade run.
func TestPlantedFormatBugsFailTheUpgradeRun(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	for _, p := range []struct {
		name  string
		plant func(u *upgradeRun)
		inv   string
		seeds int
	}{
		{"writeUngated", func(u *upgradeRun) { u.ungated = true }, invKinds, seeds.For(60, 60)},
		{"keepRunning", func(u *upgradeRun) { u.keepRunning = true }, invOld, seeds.For(32, 60)},
	} {
		if !seeds.Catch(t, &budget, 0, p.seeds, func(seed uint64) (bool, error) {
			_, err := runUpgrade(t, seed, p.plant)
			return breaks(err, p.inv)
		}) {
			t.Errorf("%s broke no %q", p.name, p.inv)
		}
	}
}
