package node

import (
	"fmt"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// askEvery is how often leaveBehind has a PG ask, twice within the heartbeat between a node's first two memberships.
const askEvery = 400_000

// drawBehind has one seed in 3 leave a control-plane leader behind, from a source of its own, so the seeds that draw
// none run as before.
func (r *nodesRun) drawBehind(seed uint64) {
	if core.NewRand(seed^0xbe41).Chance(1, 3) {
		r.behind = core.NewRand(seed ^ 0xbe42)
	}
}

// leaveBehind cuts the control-plane leader from the other voters alone, so every storage node still reaches it, crashes
// storage node down until the next leader marks its disks down, in half the draws until it marks them up again, and, once
// each of node back's devices holds that table, restarts back with the cut-off leader first in its nodes list. Back's
// devices must then hold a table again, whether the cut ends soon or lasts. Until they do and while back talks to the next
// leader, a PG asks for its next interval every askEvery, as a primary may at any time: the table each ask commits reaches
// back as a delta, which its node reports as held, so the leader sends no whole table before back's replicas start, on
// whatever table the node was handed first.
func (r *nodesRun) leaveBehind(back, down *storeRep) error {
	if slices.ContainsFunc(r.vs[:], func(v *voterRep) bool { return v.wiped }) {
		return nil // a fenced voter leaves no majority beside the cut
	}
	old := -1
	if !r.until(setupWithin, func() bool {
		old = r.leader()
		for i := range r.vs {
			if n := r.s.Node(uint32(i) + firstVoter); !n.Up() || n.Paused() {
				return false
			}
		}
		return old >= 0 && r.s.Node(back.id).Up() && r.s.Node(down.id).Up()
	}) {
		return fmt.Errorf("at %d no leader to leave behind", r.s.Time())
	}
	id := uint32(old) + firstVoter
	for i := range uint32(len(r.vs)) {
		if v := i + firstVoter; v != id {
			r.s.Partition(id, v, false)
			r.cuts = append(r.cuts, cut{id, v, r.s.Time() + 2*setupWithin})
		}
	}
	heal := func() {
		for i := range r.cuts {
			if r.cuts[i].a == id {
				r.cuts[i].healAt = 0
			}
		}
	}
	defer heal()
	if !r.until(setupWithin, func() bool { return r.leader() != old && r.leader() >= 0 }) {
		return fmt.Errorf("at %d no leader took over from voter %d", r.s.Time(), old)
	}
	// A table committed before back moves shows its first report behind, so the leader has sent it a whole table this term.
	r.askNext(r.vs[r.leader()].h.Control(), back.id)
	r.crash(down.id, 4*chunkstore.NodeDownAfter+core.Tick(r.behind.Below(uint64(8*Interval))), r.s.Time()+setupWithin)
	holds := func(least uint64) bool {
		return !slices.ContainsFunc(back.dms, func(dm *devMachine) bool {
			d := dm.dl.D
			return d == nil || d.Replica() == nil || d.Replica().Table().Epoch < least
		})
	}
	marked := func(up bool) bool {
		return r.until(setupWithin, func() bool {
			l := r.leader()
			if l < 0 || l == old {
				return false
			}
			c := r.vs[l].h.Control()
			return holds(c.Table().Epoch) && !slices.ContainsFunc(c.Disks(), func(d meta.DiskEntry) bool { return d.Node == down.id && !d.Gone && d.Up != up })
		})
	}
	if !marked(false) || r.behind.Chance(1, 2) && !marked(true) || r.vs[old].h.Control() == nil {
		return nil
	}
	for i, at := range back.ctls {
		if at.Node == id {
			back.ctls = append(slices.Clone(back.ctls[i:]), back.ctls[:i]...)
			break
		}
	}
	r.crash(back.id, 50_000+core.Tick(r.behind.Below(uint64(Interval))), r.s.Time()+setupWithin)
	r.behinds++
	// The leader forgets a node silent for node_down_after, and back waits MoveAfter on a leader that stays cut off, so
	// only a cut that ends soon has back's report find the leader that sent its previous run a table.
	upAt, askAt, healIn := core.Tick(0), core.Tick(0), core.Tick(0)
	if r.behind.Chance(3, 4) {
		healIn = 1 + core.Tick(r.behind.Below(uint64(2*Interval)))
	}
	if !r.until(setupWithin, func() bool {
		if !r.s.Node(back.id).Up() || back.nl.N == nil {
			return false
		}
		if upAt == 0 {
			upAt = r.s.Time()
		}
		if healIn != 0 && r.s.Time() >= upAt+healIn {
			healIn = 0
			heal()
		}
		if l := r.leader(); l >= 0 && r.s.Time() >= askAt && back.nl.N.Ctl().Node == uint32(l)+firstVoter {
			askAt = r.s.Time() + askEvery
			r.askNext(r.vs[l].h.Control(), back.id)
		}
		return holds(1)
	}) {
		return fmt.Errorf("at %d node %d, restarted beside the cut-off voter %d, holds no table", r.s.Time(), back.id, old)
	}
	return nil
}

// askNext has c's leader take an ask for the next interval of the first PG with no member on node id, or of the first PG.
func (r *nodesRun) askNext(c *meta.Control, id uint32) {
	t := c.Table()
	if len(t.Pools) == 0 {
		return
	}
	on := func(disk uint32) bool {
		return slices.ContainsFunc(c.Disks(), func(d meta.DiskEntry) bool { return d.ID == disk && d.Node == id })
	}
	p, at := &t.Pools[0], 0
	if i := slices.IndexFunc(p.PGs, func(e chunkstore.PGEntry) bool {
		return !slices.ContainsFunc(e.Members, func(m chunkstore.Member) bool { return on(m.Disk) })
	}); i >= 0 {
		at = i
	}
	c.Ask(chunkstore.PGFields{Epoch: t.Epoch, PG: core.PGID{Pool: p.ID, Index: uint32(at)}, Interval: p.PGs[at].Interval})
}
