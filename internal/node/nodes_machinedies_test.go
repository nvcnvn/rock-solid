package node

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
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
			if longest > meta.MoveAfter+chunkstore.RetryAfter {
				t.Errorf("seed %d: writes waited %.1f s", seed, float64(longest)/1e6)
			}
		})
	})
}
