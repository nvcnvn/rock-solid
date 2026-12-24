package sim_test

import (
	"os"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// Review, #482: late copies together with the base's link limit and its waits for a pool's kept room: every run ends,
// keeps the driver contract and leaves no buffer behind. NOLATE=1 leaves the late copies out, and it passes. It fails as a late
// copy may arrive before the message it copies: the sender hears the answer and frees a buffer still on its way.
func TestReviewLateCopiesBesideTheLinkLimitAndKeptRoom(t *testing.T) {
	full := 0
	for seed := range uint64(400) {
		set := sim.DefaultSettings()
		set.PoolBytes, set.LinkQueue, set.NetJitter = 128<<10, 24<<10, 400
		set.KeepFree = [2]int{128<<10 - 2*core.BlockSize, 128<<10 - 2*core.BlockSize}
		set.Use = func([]byte) core.BufUse { return core.UseWrite }
		if seed%2 == 1 {
			set.DropNum, set.DropDen, set.DupNum, set.DupDen = 1, 30, 1, 10
		}
		c := newCluster(seed, set, nodes(3)...)
		if os.Getenv("NOLATE") == "" {
			c.s.LateCopies(3, 5_000, func(*core.Msg) bool { return true })
		}
		rng, starts := core.NewRand(seed), core.RequestID(0)
		for range 60 {
			from := int(rng.Below(3))
			for range 1 + rng.Below(5) {
				c.ping(from, (from+1+int(rng.Below(2)))%3)
			}
			c.s.Run(int(rng.Below(12)))
			if rng.Chance(1, 40) {
				id := uint32(rng.Below(3))
				c.s.CrashRandom(id)
				c.s.Restart(id)
				starts++
				c.m[id].next = starts << 32 // a restart's own request IDs, as a real client's
			}
		}
		c.settle(t)
		if err := c.s.DriverContract(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		for i := range 3 {
			if n := c.live(i); n != 0 {
				t.Fatalf("seed %d: node %d keeps %d buffers", seed, i, n)
			}
		}
		full += c.s.LinksFull()
	}
	t.Logf("%d links broke for a full queue", full)
	if full == 0 {
		t.Error("no link reached its limit")
	}
}
