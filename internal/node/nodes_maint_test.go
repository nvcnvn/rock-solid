package node

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// maintFor is the time the maintenance run marks its node for, past its end: only the return ends the mark.
const maintFor = core.Tick(3_600_000_000)

// maintain has each leader in turn take node id's maintenance mark until the table shows it.
func (r *nodesRun) maintain(id uint32, look func(), on func(chunkstore.Mark) bool) error {
	var last error
	asked := core.Tick(0)
	if !r.until(setupWithin, func() bool {
		look()
		if l := r.leader(); l >= 0 && r.s.Time() >= asked {
			asked = r.s.Time() + Interval
			at := core.NodeID{Node: uint32(l) + firstVoter}
			r.s.Node(at.Node).Call(at, func(ctx *core.Context, acts []core.Action) []core.Action {
				last = r.vs[l].h.Control().Maintenance(ctx.Now, id, maintFor, false, false)
				return acts
			})
		}
		return on(chunkstore.MarkMaint)
	}) {
		return fmt.Errorf("node %d never went into maintenance: %w", id, last)
	}
	return nil
}

// The maintenance run marks a storage node of a 3-copy pool under writes, reboots it for longer than
// node_down_after, up to past degraded_refill_after, and at some seeds crashes the control-plane
// leader once the node counts as silent. What holds: the mark lasts while the node is away and ends
// with no command once it is back; every PG keeps the disks it had; the PGs recover, the node leads
// those it led before, and each reads back its last acknowledged write.
func runMaintReboot(t *testing.T, seed uint64) error {
	r, w := newFlapRun(t, seed)
	rng := core.NewRand(seed ^ 0x3a17)
	draw := func(from, to core.Tick) core.Tick { return core.Tick(rng.Range(uint64(from), uint64(to))) }
	node := uint32(0)
	table := func() []chunkstore.PGEntry { return w.table.Pools[0].PGs }
	of := func(m chunkstore.Member) bool { return w.addr[m.Disk].Node == node }
	on := func(mark chunkstore.Mark) bool {
		n := 0
		for _, e := range table() {
			for _, m := range e.Members {
				if of(m) {
					if n++; m.Mark != mark {
						return false
					}
				}
			}
		}
		return n > 0
	}
	disksOf := func(e chunkstore.PGEntry) (ids []uint32) {
		for _, m := range e.Members {
			ids = append(ids, m.Disk)
		}
		slices.Sort(ids)
		return ids
	}
	var before []chunkstore.PGEntry
	var bad error
	look := func() {
		w.step()
		if before == nil || bad != nil {
			return
		}
		for i, e := range table() {
			if !slices.Equal(disksOf(e), disksOf(before[i])) || slices.ContainsFunc(e.Members, func(m chunkstore.Member) bool { return m.Leaving }) {
				bad = fmt.Errorf("at %d PG %d moved from %+v to %+v", r.s.Time(), i, before[i].Members, e.Members)
			}
		}
		if !r.s.Node(node).Up() && !on(chunkstore.MarkMaint) {
			bad = fmt.Errorf("at %d the mark ended with node %d away", r.s.Time(), node)
		}
	}
	failed := func() error {
		if r.stopped() {
			return r.inv.Check()
		}
		return errors.Join(bad, w.lost)
	}
	run := func(d core.Tick) {
		for end := r.s.Time() + d; r.s.Time() < end && failed() == nil; {
			r.step()
			look()
		}
	}
	wait := func(what string, done func() bool) error {
		if !r.until(setupWithin, func() bool { look(); return failed() != nil || done() }) || failed() != nil {
			return errors.Join(fmt.Errorf("%s: %+v", what, table()), failed())
		}
		return nil
	}
	recovered := func() bool {
		return !slices.ContainsFunc(table(), func(e chunkstore.PGEntry) bool { return !e.Recovered })
	}
	run(3_000_000)
	was := slices.Clone(table())
	// Drawn from the nodes that lead a PG, as a read goes to the primary: only then do the last reads show the node's own copy.
	var leaders []uint32
	for _, e := range was {
		if n := w.addr[e.Members[0].Disk].Node; !slices.Contains(leaders, n) {
			leaders = append(leaders, n)
		}
	}
	slices.Sort(leaders)
	node = leaders[rng.Below(uint64(len(leaders)))]
	if err := r.maintain(node, look, on); err != nil {
		return errors.Join(err, failed())
	}
	before = was
	run(draw(500_000, 3_000_000))
	acked := w.ids
	away := draw(chunkstore.NodeDownAfter+4*Interval, chunkstore.DegradedRefillAfter+20*Interval)
	r.crash(node, away, r.s.Time()+away)
	back := r.s.Time() + away
	if rng.Chance(1, 3) {
		run(chunkstore.NodeDownAfter + 2*Interval)
		if l := r.leader(); l >= 0 {
			r.crash(uint32(l)+firstVoter, draw(300_000, 6_000_000), r.s.Time()+10*Interval)
		}
	}
	run(max(back, r.s.Time()) - r.s.Time())
	if w.ids == acked {
		return errors.Join(errors.New("no write went on while the node was away"), failed())
	}
	if err := wait("the mark outlives the node's return", func() bool { return r.s.Node(node).Up() && on(chunkstore.MarkUp) }); err != nil {
		return err
	}
	if err := wait("the PGs never recovered", recovered); err != nil {
		return err
	}
	leads, copies := 0, 0
	for i, e := range table() {
		if !slices.Equal(e.Members, before[i].Members) {
			return fmt.Errorf("PG %d ran on %+v and is back on %+v", i, before[i].Members, e.Members)
		}
		if of(e.Members[0]) {
			leads++
		} else if slices.ContainsFunc(e.Members, of) {
			copies++
		}
	}
	if leads == 0 {
		return fmt.Errorf("node %d leads no PG, so no read below comes from it", node)
	}
	w.quiet = true
	if err := wait("writes still out", w.idle); err != nil {
		return err
	}
	w.check()
	if err := wait("reads still out", w.idle); err != nil {
		return err
	}
	t.Logf("seed %d: node %d away %d s, primary of %d PGs, each read back from it, and a plain member of %d", seed, node, away/1_000_000, leads, copies)
	return r.settle()
}

func TestMaintainedNodeRebootsWithoutARefill(t *testing.T) {
	seeds.Run(t, 0, 3, func(seed uint64) {
		if err := runMaintReboot(t, seed); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}
