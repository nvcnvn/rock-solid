package sim_test

import (
	"encoding/binary"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A late copy comes after the message it copies, so never before one sent ahead of that.
func TestALateCopyWaitsForTheMessageItCopies(t *testing.T) {
	copies := 0
	for seed := range uint64(200) {
		set := sim.DefaultSettings()
		set.NetJitter = 400
		c := newCluster(seed, set, nodes(2)...)
		c.s.LateCopies(2, 200, func(m *core.Msg) bool { return m.Body[0] == msgRequest })
		for range 5 {
			c.ping(0, 1)
		}
		c.settle(t)
		var ids, first []uint64
		for _, ev := range c.m[1].received(msgRequest) {
			id := binary.LittleEndian.Uint64(ev.Msg.Body[1:])
			if ids = append(ids, id); !slices.Contains(first, id) {
				first = append(first, id)
			}
		}
		if !slices.Equal(first, []uint64{1, 2, 3, 4, 5}) {
			t.Fatalf("seed %d: requests %v, a copy before the message it copies", seed, ids)
		}
		copies += len(ids) - len(first)
	}
	if copies == 0 {
		t.Error("no late copy arrived")
	}
}

// Late copies beside the limit of a link and the waits for a pool's kept room: every run ends, keeps the driver
// contract and leaves no buffer behind. Were a copy to arrive before the message it copies, the sender would hear the
// answer and free a buffer still on its way.
func TestLateCopiesBesideTheLinkLimitAndKeptRoomKeepTheContract(t *testing.T) {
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
		c.s.LateCopies(3, 5_000, func(*core.Msg) bool { return true })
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
	if full == 0 {
		t.Error("no link reached its limit")
	}
}
