package node

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/clock"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// threeMachines has every run started meanwhile store on three nodes of one drive each beside the client's, which has none.
func threeMachines(t *testing.T) {
	was := devicesOn
	devicesOn = []int{0, 1, 1, 1}
	t.Cleanup(func() { devicesOn = was })
}

// longestPause is the longest any PG's writes waited, one still waiting included.
func (c *costRun) longestPause() (longest core.Tick) {
	for i := range c.pgs {
		p := &c.pgs[i]
		for _, s := range p.stops {
			longest = max(longest, s[1]-s[0])
		}
		if p.since != 0 {
			longest = max(longest, c.r.s.Time()-p.since)
		}
	}
	return longest
}

// onlyPrimariesOn stops the writes to every PG whose primary is on another node, so no live primary has a member to report.
func (c *costRun) onlyPrimariesOn(node uint32) {
	table := c.r.vs[c.r.leader()].h.Control().Table().Pools[0].PGs
	for i := range c.pgs {
		if c.nodeOf[table[i].Members[0].Disk] != node {
			c.pgs[i].next = 1 << 60
		}
	}
}

// Any one of three machines, each a voter and a storage node, loses power under writes: those it was the primary of, the
// only ones there are, go on within node_down_after, a table and a resend, whether it led the control plane or not.
func TestAMachineThatDiesStopsWritesNoLongerWhenItLedTheControlPlane(t *testing.T) {
	threeMachines(t)
	t.Run("run", func(t *testing.T) {
		seeds.Run(t, 0, 6, func(seed uint64) {
			c := newCostRun(t, seed)
			c.pause = costPause
			c.node = firstStore + 1 + uint32(seed%3)
			c.onlyPrimariesOn(c.node)
			c.run(costLead)
			l := uint32(c.r.leader())
			voter := l
			if seed/3%2 == 1 {
				voter = (l + 1) % 3
			}
			c.r.s.CrashFor(c.node, 7200*Interval)
			c.r.crash(voter+firstVoter, 60*Interval, c.r.s.Time()+60*Interval)
			c.run(30 * Interval)
			longest := c.longestPause()
			t.Logf("seed %d: leader died %v: longest pause %.1f s", seed, voter == l, float64(longest)/1e6)
			if longest > meta.MoveAfter {
				t.Errorf("seed %d: writes waited %.1f s", seed, float64(longest)/1e6)
			}
		})
	})
}

// A live storage node cut off from every voter but the leader, which then dies: its disks may be marked down, as it reaches no
// leader, but once the cut heals they are back up and its writes go on by themselves.
func TestANodeCutFromTheNewLeaderAloneComesBackOnceTheCutHeals(t *testing.T) {
	threeMachines(t)
	t.Run("run", func(t *testing.T) {
		seeds.Run(t, 0, 6, func(seed uint64) {
			c := newCostRun(t, seed)
			c.pause = costPause
			c.node = firstStore + 1 + uint32(seed%3)
			c.run(costLead)
			l := uint32(c.r.leader())
			cut := func(f func(voter uint32)) {
				for v := range uint32(len(c.r.vs)) {
					if v != l {
						f(v + firstVoter)
					}
				}
			}
			cut(func(v uint32) { c.r.s.Partition(c.node, v, false) })
			// The cut is 0 to 7.5 s old as the leader dies, and heals 3 to 12 s after.
			c.run(core.Tick(seed%4) * 2_500_000)
			c.r.crash(l+firstVoter, 60*Interval, c.r.s.Time()+60*Interval)
			c.run(core.Tick(3+seed%10) * Interval)
			cut(func(v uint32) { c.r.s.Heal(c.node, v) })
			healed := c.r.s.Time()
			c.within("a disk is down or a PG short of copies", func() bool {
				lead := c.r.leader()
				if lead < 0 {
					return false
				}
				pt := &c.r.vs[lead].h.Control().Table().Pools[0]
				for i := range pt.PGs {
					if !whole(pt, i) {
						return false
					}
				}
				return !c.anyDown() && c.row.leaders >= 2
			})
			took := c.r.s.Time() - healed
			t.Logf("seed %d: whole %.1f s after the cut healed, %d marks", seed, float64(took)/1e6, c.row.downs)
			if took > 2*meta.MoveAfter {
				t.Errorf("seed %d: %.1f s after the cut healed until every disk was up and every PG whole", seed, float64(took)/1e6)
			}
			c.verify()
			if c.row.lost != 0 {
				t.Errorf("seed %d: %d acknowledged writes lost", seed, c.row.lost)
			}
			if err := c.r.inv.Check(); err != nil {
				t.Fatal(err)
			}
		})
	})
}

func (c *costRun) anyDown() bool {
	for _, up := range c.up {
		if !up {
			return true
		}
	}
	return false
}

// failAfter is how long a broken connection of a run takes to fail at most.
var failAfter = sim.DefaultSettings().FailAfter

// slowFailures has connections take up to 6 s to fail, so nodes cut off from a voter reach it again seconds apart.
func slowFailures(t *testing.T) {
	was := failAfter
	failAfter = 6 * Interval
	t.Cleanup(func() { failAfter = was })
}

// noLiveDiskDown runs c with no write out, so no primary reports a member, through fault and 25 s more, and fails if a leader, the
// old one or a new one, marked a disk down: every node lives.
func (c *costRun) noLiveDiskDown(seed uint64, fault func()) {
	c.quiet = true
	c.run(costLead)
	term, downs := c.row.leaders, c.row.downs
	fault()
	c.run(25 * Interval)
	c.r.t.Logf("seed %d: new leader %v", seed, c.row.leaders != term)
	if n := c.row.downs - downs; n != 0 {
		c.r.t.Errorf("seed %d: %d live disks marked down, with a new leader %v", seed, n, c.row.leaders != term)
	}
	if c.anyDown() {
		c.r.t.Errorf("seed %d: a disk is still down 25 s later", seed)
	}
}

// The whole network stops for 3 to 7 s, as a switch that fails over does, and no live disk is marked down, whether the leader
// keeps the lead or another voter takes it.
func TestAStopOfTheWholeNetworkMarksNoLiveDiskDown(t *testing.T) {
	threeMachines(t)
	slowFailures(t)
	t.Run("run", func(t *testing.T) {
		seeds.Run(t, 0, 12, func(seed uint64) {
			c := newCostRun(t, seed)
			links := func(f func(a, b uint32)) {
				for a := uint32(firstVoter); a <= c.at.Node; a++ {
					for b := a + 1; b <= c.at.Node; b++ {
						f(a, b)
					}
				}
			}
			c.noLiveDiskDown(seed, func() {
				links(func(a, b uint32) { c.r.s.Partition(a, b, false) })
				c.run(core.Tick(3+seed%5) * Interval)
				links(c.r.s.Heal)
			})
		})
	})
}

// The leader's own loop stands still for 2 to 5 s and loses its connections, as a VM that is moved to another host does, its
// clocks running on, frozen with a Resumed after, or its machine suspended.
func TestALeaderThatStoodStillMarksNoLiveDiskDown(t *testing.T) {
	threeMachines(t)
	slowFailures(t)
	t.Run("run", func(t *testing.T) {
		seeds.Run(t, 0, 12, func(seed uint64) {
			c := newCostRun(t, seed)
			c.noLiveDiskDown(seed, func() {
				stop := [...]clock.Stop{clock.PauseCounted, clock.Restore, clock.Suspend}[seed/4%3]
				c.r.s.Pause(uint32(c.r.leader())+firstVoter, stop, core.Tick(2+seed%4)*Interval, true)
			})
		})
	})
}

// Every machine of a cluster of one-copy PGs restarts at once, as one machine with the only voter does: its storage node's
// restart wait runs beside the voter's, not after it, and each write waits for one of them, an election and a table.
func TestAWriteWaitsOutOneRestartWaitWhenVoterAndStoreRestartTogether(t *testing.T) {
	was := devicesOn
	devicesOn = []int{0, 1, 1}
	t.Cleanup(func() { devicesOn = was })
	t.Run("run", func(t *testing.T) {
		seeds.Run(t, 0, 6, func(seed uint64) {
			c := newCostRunOf(t, seed, 1)
			c.pause = costPause
			c.onlyPrimariesOn(c.node)
			c.run(costLead)
			c.r.s.CrashFor(c.node, 300_000)
			for v := range c.r.vs {
				c.r.crash(uint32(v)+firstVoter, 300_000, c.r.s.Time()+Interval)
			}
			c.run(20 * Interval)
			longest := c.longestPause()
			t.Logf("seed %d: longest pause %.1f s", seed, float64(longest)/1e6)
			if longest > 2*lease.DefaultConfig.Lease+Interval {
				t.Errorf("seed %d: writes waited %.1f s", seed, float64(longest)/1e6)
			}
		})
	})
}
