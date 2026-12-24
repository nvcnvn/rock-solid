package raftshard

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A follower comes back behind mib MiB of log, every machine well from then on: it gets its log, and the link to it is never closed for
// what Raft put on it. The link holds 4 MiB here: what the 32 MiB of a real one leave beside 12 MiB of a primary's copies and
// four images of 4 MiB.
func TestAFollowerFarBehindGetsItsLogWithoutBreakingItsLink(t *testing.T) {
	for _, mib := range []int{3, 64} {
		set := sim.DefaultSettings()
		set.PoolBytes, set.LinkQueue = 512<<20, 4<<20
		c := newSimClusterOn(1, plants{}, set)
		for len(c.log) < 10 && c.s.Step() {
		}
		c.crashes, c.afterCrash = false, true
		run := func(d core.Tick) {
			for end := c.s.Time() + d; c.s.Time() < end && c.s.Step(); {
			}
		}
		run(500_000)
		lead := 0
		for i, r := range c.reps {
			if r.leads {
				lead = i
			}
		}
		f, other := (lead+1)%3, (lead+2)%3
		c.s.Partition(uint32(f), uint32(lead), false)
		c.s.Partition(uint32(f), uint32(other), false)
		r := c.reps[lead]
		for i := range mib {
			c.s.Node(uint32(lead)).Call(r.loop, func(ctx *core.Context, acts []core.Action) []core.Action {
				r.out.Reset()
				v := make([]byte, 1<<20-64)
				v[0] = byte(i + 1)
				if err := r.s.Propose(ctx, v, &r.out); err != nil {
					t.Fatal(err)
				}
				return r.finish(ctx, acts)
			})
			run(20_000)
		}
		run(sec5)
		behind := c.maxApplied - c.reps[f].index
		if !r.leads || behind < uint64(mib) {
			t.Fatalf("the case shows nothing: leader %v, follower %d behind", r.leads, behind)
		}
		full := c.s.LinksFull()
		c.s.Heal(uint32(f), uint32(lead))
		c.s.Heal(uint32(f), uint32(other))
		from := c.s.Time()
		noLease := core.Tick(0)
		first := core.Tick(0)
		for c.reps[f].index < c.maxApplied && c.s.Time() < from+120_000_000 {
			run(1_000)
			c.s.Node(uint32(lead)).Call(r.loop, func(ctx *core.Context, acts []core.Action) []core.Action {
				if ok := r.holder.Valid(c.reps[f].loop, lease.Now(ctx)); ok && first == 0 {
					first = c.s.Time()
				} else if !ok && first != 0 {
					noLease += 1_000
				}
				return acts
			})
		}
		n := c.s.LinksFull() - full
		t.Logf("%d MiB behind: level %v after %d ms, link closed full %d times, leader without the follower's lease %d ms after it first had it", mib, c.reps[f].index >= c.maxApplied, (c.s.Time()-from)/1000, n, noLease/1000)
		if c.reps[f].index < c.maxApplied || n > 0 {
			t.Errorf("%d MiB behind: the follower is %d entries behind; its link was closed %d times for a full queue", mib, c.maxApplied-c.reps[f].index, n)
		}
	}
}

const sec5 = core.Tick(5_000_000)
