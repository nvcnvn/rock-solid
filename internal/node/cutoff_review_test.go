package node

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim/clock"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// The control plane's leader stands still for 2.2 s of each 8 s, keeping its connections, and a storage node dies that was the
// primary of every PG written to, so no live primary reports it: the writes go on within two minutes all the same.
func TestWritesOfADeadPrimaryGoOnThoughTheLeaderStandsStillNowAndThen(t *testing.T) {
	threeMachines(t)
	t.Run("run", func(t *testing.T) {
		seeds.Run(t, 0, 4, func(seed uint64) {
			c := newCostRun(t, seed)
			c.pause = costPause
			c.node = firstStore + 1 + uint32(seed%3)
			c.onlyPrimariesOn(c.node)
			c.run(costLead)
			c.r.s.CrashFor(c.node, 7200*Interval)
			terms := c.row.leaders
			for range 15 {
				if l := c.r.leader(); l >= 0 {
					c.r.s.Pause(uint32(l)+firstVoter, clock.PauseCounted, 2_200_000, false)
				}
				c.run(8 * Interval)
			}
			longest := c.longestPause()
			t.Logf("seed %d: longest pause %.1f s, %d disk marks, %d new leaders", seed, float64(longest)/1e6, c.row.downs, c.row.leaders-terms)
			if longest > core.Tick(4)*meta.MoveAfter {
				t.Errorf("seed %d: writes waited %.1f s", seed, float64(longest)/1e6)
			}
		})
	})
}

// The leader's machine is suspended, or stopped with its clocks frozen and no Resumed, for 2 to 8 s and loses its connections.
func TestALeaderSuspendedOrFrozenMarksNoLiveDiskDown(t *testing.T) {
	threeMachines(t)
	slowFailures(t)
	t.Run("run", func(t *testing.T) {
		seeds.Run(t, 0, 12, func(seed uint64) {
			c := newCostRun(t, seed)
			c.noLiveDiskDown(seed, func() {
				stop := clock.Suspend
				if seed/7%2 == 1 {
					stop = clock.PauseFrozen
				}
				c.r.s.Pause(uint32(c.r.leader())+firstVoter, stop, core.Tick(2+seed%7)*Interval, true)
			})
		})
	})
}

// Three of five storage nodes die at once, and only PGs that lose no more than their primary are written to: they keep min_live members.
func TestWritesThatOnlyLoseTheirPrimaryAsThreeOfFiveNodesDie(t *testing.T) {
	was := devicesOn
	devicesOn = []int{0, 1, 1, 1, 1, 1}
	t.Cleanup(func() { devicesOn = was })
	var sum, most core.Tick
	n := 0
	t.Run("run", func(t *testing.T) {
		seeds.Run(t, 0, 20, func(seed uint64) {
			c := newCostRun(t, seed)
			c.pause = costPause
			dead := func(disk uint32) bool { return c.nodeOf[disk] <= firstStore+3 }
			table := c.r.vs[c.r.leader()].h.Control().Table().Pools[0].PGs
			left := 0
			for i := range c.pgs {
				lost := 0
				for _, m := range table[i].Members {
					if dead(m.Disk) {
						lost++
					}
				}
				if lost != 1 || !dead(table[i].Members[0].Disk) {
					c.pgs[i].next = 1 << 60
				} else {
					left++
				}
			}
			if left == 0 {
				return
			}
			c.run(costLead)
			for id := uint32(firstStore + 1); id <= firstStore+3; id++ {
				c.r.s.CrashFor(id, 7200*Interval)
			}
			c.run(40 * Interval)
			w := c.longestPause()
			sum, most, n = sum+w, max(most, w), n+1
		})
	})
	if n > 0 {
		t.Logf("TRADE: %d runs, writes waited %.1f s on average, %.1f at most", n, float64(sum)/float64(n)/1e6, float64(most)/1e6)
	}
}
