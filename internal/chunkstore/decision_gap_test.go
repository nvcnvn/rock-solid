package chunkstore

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// gapRig is X, 7s acknowledged on three disks and untouched since. Interval 2, of disks 1 and 2, activated, a table says so, and nothing is
// written. Disk 2's record of that decision, its log's newest, loses sectors of its header, and disk 2 restarts. Interval 3 has disk 3
// back and disk 1 down.
func gapRig(t *testing.T, sectors int, p disklog.Plants, gapVouches bool) unfoundRig {
	t.Helper()
	tbl := rtable(1, 2)
	tbl.Pools[0].Replicas = 2
	tbl.Pools[0].PGs[0].Members = []Member{upAs(1), upAs(2), upAs(3)}
	c := unfoundRig{rcluster: newRClusterWith(t, tbl, sim.New(1, sim.DefaultSettings()), func(cfg *Config) { cfg.Log.Plants = p }), ch: chunkIn(pg0, 1, 0)}
	c.plant(func(p *replicaPlants) { p.gapVouches = gapVouches })
	c.acked(c.ch, 7)
	c.s.Partition(0, 2, false)
	c.s.Partition(1, 2, false)
	c.interval(2, 0, upAs(1), upAs(2), downAs(3))
	if _, e := c.table.entry(pg0); e.Activated != 2 {
		t.Fatal("no table records interval 2 active")
	}
	c.runFor(100 * RetryAfter)
	c.tearNewest(2, sectors, disklog.EntryDecision)
	c.s.Partition(0, 1, false)
	c.restart(2)
	c.s.Heal(1, 2)
	heldReplyTable(c.rcluster, 3, false, downAs(1), upAs(2), upAs(3))
	c.runFor(100 * RetryAfter)
	return c
}

// A PG whose every up disk of the last activated interval lost its record of that decision has nobody left to say what it kept.
// One lost sector of the header the others rebuild, and X reads on. With two gone the disk names an older decision than the table
// proves it logged: the PG waits for disk 1, or for an operator where disk 1 is gone, and X is there after either. With DecisionDropped
// one sector costs what two do. With gapVouches (epoch's neg-decision-gap-vouches) peering takes the disk at its word and X reads as zeros.
func TestADecisionLostAfterItsIntervalActivatedDropsNoWrite(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		sectors int
		dropped bool
	}{{1, false}, {1, true}, {2, false}} {
		t.Run(fmt.Sprintf("%d sectors, DecisionDropped %v", tc.sectors, tc.dropped), func(t *testing.T) {
			t.Parallel()
			waits := tc.sectors > 1 || tc.dropped
			p := disklog.Plants{DecisionDropped: tc.dropped}
			for _, gone := range []bool{false, true} {
				c := gapRig(t, tc.sectors, p, false)
				if !waits {
					c.reads("from disks 2 and 3", StatusOK, 7)
					continue
				}
				c.reads("with nobody to say what interval 2 kept", StatusRefused, 0)
				if gone {
					if g, err := giveUpAsLed(c.rcluster, func(d uint32) bool { return d == 1 }); err != nil || g.Drop {
						t.Fatalf("the leader's give-up is %+v, %v", g, err)
					}
				} else {
					c.s.Heal(0, 1)
					c.s.Heal(0, 2)
					heldReplyTable(c.rcluster, 4, false, upAs(1), upAs(2), upAs(3))
				}
				c.untilActive()
				c.runFor(100 * RetryAfter)
				c.reads(fmt.Sprint("disk 1 gone: ", gone), StatusOK, 7)
			}
			if waits {
				c := gapRig(t, tc.sectors, p, true)
				if st, b := readBlock(c.rcluster, c.ch); st == StatusRefused || st == StatusOK && b[0] == 7 {
					t.Errorf("planted: X reads as status %v, %v: the test shows nothing", st, b[:min(1, len(b))])
				}
			}
		})
	}
}

// Interval 3 kept W, 8s nobody heard OK for, in doubt, as never served. Interval 4 finds it whole on disk 1 and serves it, and its decision says
// "never served" no more. A header sector of that decision's record rots on disk 2, which
// restarts, disk 1 goes down, and disk 4, which proves that no client heard OK for W, is back. A client read W, so it is not rolled
// back to X, 7s, but unfound until disk 1 is back. Nor is it where disk 2 forgets the decision and says "never served" once more, as the table records 4 active.
// Served before a table does, W then goes.
func TestAVersionServedByADecisionThatRottedIsNotRolledBack(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ forgets, before bool }{{}, {forgets: true}, {forgets: true, before: true}} {
		t.Run(fmt.Sprintf("%+v", tc), func(t *testing.T) {
			t.Parallel()
			left := Member{Disk: 3, Leaving: true}
			tbl := rtable(1, 2)
			tbl.Pools[0].PGs[0].Members = []Member{upAs(1), upAs(2), upAs(4), left}
			c := unfoundRig{rcluster: newRClusterWith(t, tbl, sim.New(1, sim.DefaultSettings()), func(cfg *Config) { cfg.Log.Plants.DecisionDropped = tc.forgets }), ch: chunkIn(pg0, 1, 0)}
			until := func(what string, done func() bool) {
				t.Helper()
				for i := 0; !done(); i++ {
					if i > 1_000_000 || !c.step() {
						t.Fatal("never: ", what)
					}
				}
			}
			c.acked(c.ch, 7)
			c.interval(2, 0, upAs(1), downAs(2), upAs(4), left)
			c.drop = func(n int, a *core.Action) bool {
				return n == 0 && a.Kind == core.ActNetSend && a.Msg.Len >= headSize && Kind(a.Msg.Body[1]) == KindReplicaWrite && a.Peer.Node == 3
			}
			w := MakeVersion(2, 1)
			c.write(pg0, c.ch, 0, bytes.Repeat([]byte{8}, core.BlockSize))
			until("W on disks 1 and 3", func() bool {
				return c.reps[0].Store().newestWhole(testPool, c.ch) == w && c.reps[2].Store().newestWhole(testPool, c.ch) == w
			})
			its, _ := durableWrites(c.reps[0].Store(), c.ch, w)
			c.rotRecord(0, its[0])
			c.restart(1)
			c.drop = nil
			c.s.Partition(0, 3, false)
			c.s.Partition(1, 3, false)
			full := func() {
				c.call(0, func(ctx *core.Context, r *Replica, _ *ReplicaOutput) { r.disk(2).noSpace = max(ctx.Now, 1) })
			}
			heldReplyTable(c.rcluster, 3, false, upAs(1), upAs(2), downAs(4))
			until("a read from disk 3", func() bool { return len(c.reps[0].recs) > 0 && c.reps[0].recs[0].from == 3 })
			full()
			until("a copy on disk 1", func() bool { return len(c.reps[0].recs) == 0 })
			if !c.unserved(2) {
				t.Fatal("disk 2 does not say that W was never served")
			}
			full()
			c.unrecorded = tc.before
			c.plant(func(p *replicaPlants) { p.serveBeforeTable = tc.before })
			c.publish(c.next(func(t *Table) { setInterval(t, pg0, 4) }), true)
			st, b := StatusRefused, []byte(nil)
			for i := 0; st != StatusOK && i < 50; i++ {
				full()
				st, b = readBlock(c.rcluster, c.ch)
				c.runFor(RetryAfter)
			}
			if st != StatusOK || b[0] != 8 || c.unserved(2) {
				t.Fatalf("interval 4 reads as status %v, %v; disk 2 says never served: %v", st, b[:min(1, len(b))], c.unserved(2))
			}
			for _, cut := range [][2]uint32{{0, 1}, {0, 3}, {1, 2}, {3, 2}} {
				c.s.Partition(cut[0], cut[1], false)
			}
			c.tearNewest(2, 1, disklog.EntryDecision)
			c.restart(2)
			c.s.Heal(1, 3)
			if tc.before {
				c.unrecorded, c.activations, c.recorded = false, nil, 0
			}
			heldReplyTable(c.rcluster, 5, false, downAs(1), upAs(2), upAs(4))
			c.runFor(40 * RetryAfter)
			if st, b = readBlock(c.rcluster, c.ch); (st == StatusOK && b[0] != 8) != tc.before {
				t.Fatalf("a client read W, 8s; with disk 1 down the chunk reads as status %v, %v; want it rolled back: %v", st, b[:min(1, len(b))], tc.before)
			}
			if tc.before {
				return
			}
			c.s.Heal(0, 1)
			c.s.Heal(0, 3)
			c.interval(6, 0, upAs(1), upAs(2), upAs(4))
			c.runFor(100 * RetryAfter)
			c.reads("with disk 1 back", StatusOK, 8)
		})
	}
}

// Interval 3, of disks 1 and 3, writes V and answers its client OK. Disk 1 is formatted again and its node answers for a new, empty disk, and in interval 4 disk 3 is down
// and 2, which lacks V, is back. Nobody answers for disk 1, so interval 4 decides nothing, and once 3 is back V is read. With answerForOldDisk and gapVouches (epoch's
// neg-answer-for-old-disk) the new disk's word that it never had V counts, though it lacks interval 3's decision, and disk 2 persists a decision without V, which goes.
func TestANewDiskDoesNotAnswerForItsOldID(t *testing.T) {
	t.Parallel()
	for _, plant := range []bool{false, true} {
		tbl := rtable(1, 2)
		tbl.Pools[0].Replicas = 2
		tbl.Pools[0].PGs[0].Members = []Member{upAs(1), upAs(2), upAs(3)}
		c := unfoundRig{rcluster: newRCluster(t, tbl), ch: chunkIn(pg0, 1, 0)}
		c.plant(func(p *replicaPlants) { p.answerForOldDisk, p.gapVouches = plant, plant })
		c.acked(c.ch, 7)
		c.interval(2, 0, upAs(3), upAs(2), downAs(1))
		heldReplyTable(c.rcluster, 3, false, upAs(3), upAs(1), downAs(2))
		c.untilActive()
		c.acked(c.ch, 8)
		c.logs[0], c.reformat[0] = 0xf0f0, true
		c.onFormat = func(int) uint32 { return 4 }
		c.s.CrashRandom(0)
		c.s.Restart(0)
		for !c.s.Node(0).Up() && c.step() {
		}
		c.s.Partition(0, 2, false)
		c.s.Partition(1, 2, false)
		heldReplyTable(c.rcluster, 4, false, upAs(2), upAs(1), downAs(3))
		c.runFor(100 * RetryAfter)
		c.s.Heal(0, 2)
		c.s.Heal(1, 2)
		c.interval(5, 0, upAs(2), upAs(3), downAs(1))
		if st, b := readBlock(c.rcluster, c.ch); st != StatusOK || (b[0] != 8) != plant {
			t.Errorf("planted %v: V, acknowledged as 8s, reads %v %v", plant, st, b[:min(1, len(b))])
		}
	}
}
