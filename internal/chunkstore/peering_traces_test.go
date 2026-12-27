package chunkstore

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
)

// Each peering bug a seeded run meets too rarely to scan for breaks its invariant on its trace, which the correct code passes.
func TestPlantedPeeringBugsBreakTheirTraces(t *testing.T) {
	t.Parallel()
	breakTraces(t, []plantedTrace{
		{"no ask after a restart", invActivates, noAskTrace},
		{"restart in the old interval", invNotAgain, oldIntervalTrace},
		{"decided by its own interval", invAckedKept, ownIntervalTrace},
		{"recovered from a primary that lacks the chunk", invOneVersion, listedSourceTrace},
		{"a list cleared with no source", invKeptWritten, noSourceTrace},
		{"merged before the kept version came", invKeptWritten, mergeEarlyTrace},
	})
}

// ends checks the cluster at the end of its trace, err being where inv is broken there.
func (c *rcluster) ends(inv string, err error) error {
	if c.found == nil && err != nil {
		c.inv.Register(inv, func() error { return err })
		c.found = c.inv.Check()
	}
	return c.found
}

// begins reports a disk that holds ch and whose block 0 of it does not begin with want.
func (c *rcluster) begins(ch core.ChunkID, want ...byte) error {
	for n, r := range c.reps {
		if got := c.diskBlock(n, ch, 0)[:len(want)]; r.Store().Newest(testPool, ch) != 0 && !bytes.Equal(got, want) {
			return fmt.Errorf("disk %d holds %#x under version %#x, want %#x", c.ids[n], got, c.newest(n, ch), want)
		}
	}
	return nil
}

// okWrite writes data at off of ch and waits for its OK and for the cluster to settle.
func (c *rcluster) okWrite(ch core.ChunkID, off uint32, data []byte) {
	c.t.Helper()
	id := c.write(pg0, ch, off, data)
	c.until(id)
	if rp := c.reply(id); rp.Status != StatusOK {
		c.t.Fatalf("the write of %#x answered %+v", data[0], rp)
	}
	c.settle()
}

func block(fill byte) []byte { return bytes.Repeat([]byte{fill}, core.BlockSize) }

const invNotAgain = "a primary that restarted activates no interval it led before"

// restartedPrimary restarts disk 2, primary of PG 0 in interval 1, under a table that did not change, and runs it on for a few retries.
func restartedPrimary(t *testing.T, set func(p *replicaPlants)) *rcluster {
	c := plantedPG2(t, set)
	c.okWrite(chunkIn(pg0, 1, 0), 0, block(1))
	c.s.CrashRandom(1)
	c.s.Restart(1)
	for !c.s.Node(1).Up() && c.step() {
	}
	c.runFor(2 * lease.DefaultConfig.Lease)
	return c
}

// noAskTrace is neg-restart-no-ask's trace: the primary restarts, and the leader starts the interval it asks for.
func noAskTrace(t *testing.T, plant bool) error {
	c := restartedPrimary(t, func(p *replicaPlants) { p.neverAsk = plant })
	if len(c.asks) > 0 {
		c.publish(c.next(members(Member{Disk: 2}, Member{Disk: 3})), true)
	}
	c.runFor(3 * RetryAfter)
	return c.ends(invActivates, c.inactive())
}

// oldIntervalTrace is the trace of a restarted primary that peers in the interval it led before, in which it would give a version it lost
// to another write.
func oldIntervalTrace(t *testing.T, plant bool) error {
	c := restartedPrimary(t, func(p *replicaPlants) { p.peerInOldInterval = plant })
	var err error
	if i := c.reps[1].lead(pg0); i >= 0 && c.reps[1].leads[i].active {
		err = fmt.Errorf("disk 2 is active in interval %d", c.reps[1].leads[i].interval)
	}
	return c.ends(invNotAgain, err)
}

// ownIntervalTrace is neg-decide-by-own-interval's trace: W is on disks 1 and 2 alone when interval 2 marks disk 3 down, keeps it and
// acknowledges it; interval 3 has disk 3, which was up in W's interval and lacks it, back and disk 1 down.
func ownIntervalTrace(t *testing.T, plant bool) error {
	c := plantedOn(t, rtable(1, 2), func(p *replicaPlants) { p.ownInterval = plant })
	ch := chunkIn(pg0, 1, 0)
	c.s.Partition(0, 2, false)
	w := c.incWrite(map[core.RequestID]incWrite{}, ch, 1, 1)
	c.inv.Register(invAckedKept, c.keepsAcked(ch, w))
	c.runFor(100_000)
	c.publish(c.next(members(Member{Disk: 1}, Member{Disk: 2}, Member{Disk: 3, Mark: MarkDown})), true)
	c.until(w)
	if rp := c.reply(w); rp.Status != StatusOK || intervalOf(rp.Version) != 1 {
		t.Fatalf("W answered %+v", rp)
	}
	c.settle()
	c.s.Heal(0, 2)
	c.publish(c.next(members(Member{Disk: 2}, Member{Disk: 3}, Member{Disk: 1, Mark: MarkDown})), true)
	c.settle()
	return c.found
}

// listedSourceTrace is the trace of a primary that serves the recovery of a chunk it lacks: disk 3 alone takes the newest write, and
// interval 4 puts disk 2, which lacks it, before disk 3 and the empty disk 1.
func listedSourceTrace(t *testing.T, plant bool) error {
	c := lackingPrimary(t, func(p *replicaPlants) { p.recoverFromListed, p.sourceUnproven = plant, plant }, Member{Disk: 2}, Member{Disk: 3}, Member{Disk: 1})
	c.runFor(5 * RetryAfter)
	c.settle()
	return c.ends(invOneVersion, c.begins(chunkIn(pg0, 1, 0), 2))
}

// lackingPrimary is a cluster whose chunk 0 of PG 0 holds 1s on disk 2 and, written once disk 2 was marked down, 2s on disk 3, as interval 4
// starts with members ms.
func lackingPrimary(t *testing.T, set func(p *replicaPlants), ms ...Member) *rcluster {
	c := plantedPG2(t, set)
	ch := chunkIn(pg0, 1, 0)
	c.okWrite(ch, 0, block(1))
	c.publish(c.next(members(Member{Disk: 3}, Member{Disk: 2, Mark: MarkDown})), false)
	c.publish(c.next(func(t *Table) { t.Pools[0].MinLive = 1; setInterval(t, pg0, 3) }), true)
	c.okWrite(ch, 0, block(2))
	c.publish(c.next(members(ms...)), true)
	return c
}

// mergeEarlyTrace is sub-block spike M8's trace: a partial-block write reaches a primary that lacks the kept version of the block, before
// recovery brings it.
func mergeEarlyTrace(t *testing.T, plant bool) error {
	c := lackingPrimary(t, func(p *replicaPlants) { p.mergeWhileLacking, p.listerOrders, p.noRecovery = plant, plant, true }, Member{Disk: 2}, Member{Disk: 3})
	ch := chunkIn(pg0, 1, 0)
	w := c.write(pg0, ch, 1, []byte{3})
	c.runFor(100_000)
	for _, r := range c.reps {
		r.plant.noRecovery = false
	}
	c.runFor(5 * RetryAfter)
	if rp, ok := c.cl.replies[w]; !ok || rp.Status != StatusOK {
		t.Fatalf("the partial write answered %+v, %v", rp, ok)
	}
	return c.ends(invKeptWritten, c.begins(ch, 2, 3, 2))
}

// noSourceTrace is the trace of a chunk whose one source rots after peering decided on it: disk 3, which alone took the newest write, answers its
// recovery read rotten, and the primary, which holds the write before, answers a client's reads unfound, never with other bytes.
func noSourceTrace(t *testing.T, plant bool) error {
	c := lackingPrimary(t, func(p *replicaPlants) { p.clearNoSource, p.noRecovery = plant, true }, Member{Disk: 2}, Member{Disk: 3})
	ch := chunkIn(pg0, 1, 0)
	c.rotAt(2, ch, 0, 0)
	for _, r := range c.reps {
		r.plant.noRecovery = false
	}
	c.runFor(5 * RetryAfter)
	id := c.read(pg0, ch, 0, 1, 1)
	c.until(id)
	var err error
	if rp := c.reply(id); rp.Status == StatusOK && c.cl.data[id][0] != 2 {
		err = fmt.Errorf("the chunk of 2s reads %d", c.cl.data[id][0])
	} else if !plant && rp.Status != StatusUnfound {
		t.Fatalf("the read answered %+v", rp)
	}
	return c.ends(invKeptWritten, err)
}
