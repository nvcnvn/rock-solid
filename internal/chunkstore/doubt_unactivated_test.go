package chunkstore

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// unsent has disk n's node send disk to's no message of kind, beside what the rig drops already.
func (c unfoundRig) unsent(kind Kind, from, to uint32) {
	was := c.drop
	c.drop = func(n int, a *core.Action) bool {
		return was != nil && was(n, a) || uint32(n) == from-1 && a.Kind == core.ActNetSend && a.Peer.Node == to-1 && a.Msg.Len >= headSize && Kind(a.Msg.Body[1]) == kind
	}
}

// idles starts interval k and runs it for a while: it must not activate.
func (c unfoundRig) idles(k uint32, members ...Member) {
	c.t.Helper()
	heldReplyTable(c.rcluster, k, false, members...)
	c.runFor(40 * RetryAfter)
	if c.active() {
		c.t.Fatalf("interval %d activated", k)
	}
}

// unlistedRig has W reach disk 1 alone, unacknowledged. Interval 3, of disks 1 and 2, keeps it from there. Disk 1 never gets its list,
// so 3 never activates and nobody reads W, unless served: then 3 activates and a client reads W, though no table records that. W's record rots on disk 1, which restarts.
func unlistedRig(t *testing.T, served bool, set func(*replicaPlants)) (unfoundRig, *epochChecks) {
	t.Helper()
	c := newUnfoundRig(t, upAs(1), upAs(2), upAs(3))
	x := watchEpochs(c.rcluster, nil)
	c.inv = sim.Invariants{} // the test reads x's verdict itself
	c.plant(func(p *replicaPlants) { set(p); p.noRecovery = true })
	c.interval(2, 0, upAs(1), downAs(2), upAs(3))
	w := c.wOnPrimary()[0]
	c.drop = nil
	c.s.Partition(0, 2, false)
	c.s.Partition(1, 2, false)
	if served {
		heldReplyTable(c.rcluster, 3, false, upAs(1), upAs(2), downAs(3))
		c.untilActive()
		c.reads("in interval 3", StatusOK, 8)
	} else {
		c.unsent(KindPersist, 2, 1)
		c.idles(3, upAs(2), upAs(1), downAs(3))
	}
	c.activations = nil
	c.rotRecord(0, w)
	c.noteRot(0, c.ch, 0, w.entry.Version)
	c.restart(1)
	c.drop = nil
	return c, x
}

// back brings disk 3 back in interval k, with every disk up.
func (c unfoundRig) back(k uint32) {
	c.s.Heal(0, 2)
	c.s.Heal(1, 2)
	c.plant(func(p *replicaPlants) { p.noRecovery = false })
	heldReplyTable(c.rcluster, k, true, upAs(2), upAs(1), upAs(3))
	c.runFor(100 * RetryAfter)
}

// Disk 3, back, proves that no client heard OK for W, and disk 1, which was up in interval 3 and has no decision of it, that 3 never activated: the
// chunk is read as before W. Where 3 activated, disk 1 has its decision, and W stays, unfound: a client read it. With idleUnheard (epoch's neg-doubt-idle-unheard)
// the chunk waits with every disk up, and the seeded check says so.
func TestAnIntervalAnUpDiskNeverPersistedServedNobody(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ served, planted bool }{{}, {served: true}, {planted: true}} {
		t.Run(fmt.Sprintf("%+v", tc), func(t *testing.T) {
			t.Parallel()
			c, x := unlistedRig(t, tc.served, func(p *replicaPlants) { p.idleUnheard = tc.planted })
			c.back(4)
			if !tc.served && !tc.planted {
				c.reads("with every disk up", StatusOK, 7)
			} else {
				c.reads("with every disk up", StatusUnfound, 0)
			}
			if got := x.errs[invWaitsForADisk] != nil; got != tc.planted {
				t.Errorf("the seeded check fails: %v, want %v", got, tc.planted)
			}
		})
	}
}

// The same with an interval more before disk 3 is back, which leaves the chunk unfound: its newest decision then had no copy.
func TestAChunkWaitsOnThroughAnotherDecisionOnceItsCopyWent(t *testing.T) {
	t.Parallel()
	c, _ := unlistedRig(t, false, func(*replicaPlants) {})
	heldReplyTable(c.rcluster, 4, true, upAs(2), upAs(1), downAs(3))
	c.runFor(100 * RetryAfter)
	c.reads("with W gone and disk 3 down", StatusUnfound, 0)
	c.back(5)
	c.reads("with disk 3 back", StatusOK, 7)
}

// Intervals 3 and 4, of disks 1 and 2, both keep W from disk 1. Both disks have decision 3, though the primary never hears so from disk 2, and disk 1 alone has 4. Disk 1 then loses
// W's record, and with it its say. No reply names decision 4, and none tells 3 from an interval that served W: the chunk waits, and the seeded check lets it.
func TestAChunkWaitsWhereAnOlderIntervalMayHaveServedIt(t *testing.T) {
	t.Parallel()
	c := newUnfoundRig(t, upAs(1), upAs(2), upAs(3))
	x := watchEpochs(c.rcluster, nil)
	c.plant(func(p *replicaPlants) { p.noRecovery = true })
	c.interval(2, 0, upAs(1), downAs(2), upAs(3))
	top := Extent{Header: c.wOnPrimary()[0].lba}
	c.drop = nil
	c.s.Partition(0, 2, false)
	c.s.Partition(1, 2, false)
	c.unsent(KindPersistAck, 2, 1)
	c.idles(3, upAs(1), upAs(2), downAs(3))
	c.drop = nil
	c.unsent(KindPersist, 1, 2)
	c.idles(4, upAs(1), upAs(2), downAs(3))
	c.loseTop(1, top)
	c.restart(1)
	c.drop = nil
	c.back(5)
	c.reads("with disk 1's record of W lost", StatusUnfound, 0)
	if err := x.errs[invWaitsForADisk]; err != nil {
		t.Error(err)
	}
}

// W, ordered with disks 1 and 3 up, reaches disk 1 alone, unacknowledged. Interval 3, of disks 1, 2 and 4, keeps W from there and a client reads it. Then disk 2 forgets the decision of
// 3, its newest record, and restarts, and disk 1 goes down as disk 3, which proves that nobody heard OK for W, is back. Taken at its word, disk 2 would prove that 3 never activated. It is not: the damaged
// record still names the decision; or a table recorded that 3 activated; or the log goes on after the record, which is lost then. So W stays, unfound, until disk 1 is back.
func TestADiskThatForgotADecisionDoesNotProveItsIntervalServedNobody(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		sectors         int
		recorded, after bool
		log             disklog.Plants
		plant           replicaPlants
	}{
		{name: "the record still names it", sectors: 1, log: disklog.Plants{DecisionDropped: true}},
		{name: "a table recorded it", sectors: 2, recorded: true, plant: replicaPlants{gapVouches: true}},
		{name: "the log goes on after it", after: true, plant: replicaPlants{lostCounts: true}},
	} {
		for _, planted := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, planted %v", tc.name, planted), func(t *testing.T) {
				t.Parallel()
				var log disklog.Plants
				if planted {
					log = tc.log
				}
				tbl := rtable(1, 2)
				tbl.Pools[0].Replicas = 2
				tbl.Pools[0].PGs[0].Members = []Member{upAs(1), upAs(4), upAs(2), upAs(3)}
				c := unfoundRig{rcluster: newRClusterWith(t, tbl, sim.New(1, sim.DefaultSettings()), func(cfg *Config) { cfg.Log.Plants = log }), ch: chunkIn(pg0, 1, 0)}
				c.acked(c.ch, 7)
				c.plant(func(p *replicaPlants) {
					if planted {
						*p = tc.plant
					}
					p.noRecovery = true
				})
				c.interval(2, 0, upAs(1), downAs(4), downAs(2), upAs(3))
				c.wOnPrimary()
				c.drop = nil
				for d := range uint32(4) {
					if d != 2 {
						c.s.Partition(d, 2, false)
					}
				}
				if tc.recorded {
					c.interval(3, 0, upAs(1), upAs(4), upAs(2), downAs(3))
				} else {
					heldReplyTable(c.rcluster, 3, false, upAs(1), upAs(4), upAs(2), downAs(3))
					c.untilActive()
				}
				c.reads("in interval 3", StatusOK, 8)
				if tc.after {
					at, _ := newestRecord(c.s.Node(1).Disk(0), uint64(c.reps[1].Store().log.Superblock().SegmentBlocks))
					c.acked(chunkIn(pg0, 1, 1), 9)
					disklogtest.RotHeader(c.s.Node(1).Disk(0), at, 24, 0x10)
				} else {
					c.tearNewest(2, tc.sectors, disklog.EntryDecision)
				}
				c.activations = nil
				for d := range uint32(4) {
					c.s.Heal(d, 2)
					if d != 0 {
						c.s.Partition(0, d, false)
					}
				}
				c.restart(2)
				c.plant(func(p *replicaPlants) { p.noRecovery = false })
				heldReplyTable(c.rcluster, 4, false, downAs(1), upAs(4), upAs(2), upAs(3))
				c.untilActive()
				c.runFor(100 * RetryAfter)
				if planted {
					c.reads("planted: rolled back though read", StatusOK, 7)
					return
				}
				c.reads("with disk 1, which alone holds W, down", StatusUnfound, 0)
				for d := uint32(1); d < 4; d++ {
					c.s.Heal(0, d)
				}
				heldReplyTable(c.rcluster, 5, false, upAs(1), upAs(4), upAs(2), upAs(3))
				c.untilActive()
				c.runFor(100 * RetryAfter)
				c.reads("with disk 1 back", StatusOK, 8)
			})
		}
	}
}
