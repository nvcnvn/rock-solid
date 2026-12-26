package chunkstore

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// rottedRun is formerOverRun with disk 1 losing Y to rot, not with a record: its restarts do not make it lost again.
func rottedRun(t *testing.T, set func(*replicaPlants)) unfoundRig {
	t.Helper()
	c := landRig(t, set)
	c.untilGated(0)
	return c
}

// block is what block b reads on the primary.
func (c unfoundRig) block(b uint32) byte {
	c.t.Helper()
	id := c.read(pg0, c.ch, b*core.BlockSize, core.BlockSize, c.primary(pg0))
	c.until(id)
	if rp := c.reply(id); rp.Status != StatusOK {
		c.t.Fatalf("block %d reads as status %v", b, rp.Status)
	}
	return c.cl.data[id][0]
}

// An operator gives the chunk up while the primary holds its copy of the refill gated, a client writes another block, and the
// primary restarts. Then block 0 reads the same from each disk, and nobody wrote it since the give-up: it reads Y, which the
// primary's log held whole. With lateCopyListed the give-up drops that copy in memory alone and a replay maps it under the later
// write, and with revertTrustsCopy the replay does not doubt it, so the two disks hold different bytes under one version.
func TestAGiveUpBesideARefillTheLogHoldsLeavesOneCopyAfterARestart(t *testing.T) {
	t.Parallel()
	run := func(trusts bool, set func(*replicaPlants)) (after, first, second byte) {
		c := rottedRun(t, set)
		c.storePlants.revertTrustsCopy = trusts
		c.cutOff3()
		c.giveUpGated(4)
		c.runFor(6 * RetryAfter)
		after = c.block(0)
		id := c.write(pg0, c.ch, core.BlockSize, bytes.Repeat([]byte{9}, core.BlockSize))
		c.until(id)
		c.settle()
		c.restart(1)
		c.onto(5, both...)
		c.runFor(6 * RetryAfter)
		first = c.block(0)
		c.onto(6, Member{Disk: 2}, Member{Disk: 1})
		c.runFor(6 * RetryAfter)
		return after, first, c.block(0)
	}
	if after, first, second := run(false, func(*replicaPlants) {}); after != 8 || first != 8 || second != 8 {
		t.Errorf("after the give-up block 0 reads %d, after a restart %d with disk 1 leading and %d with disk 2: want Y, 8", after, first, second)
	}
	if _, first, second := run(true, func(p *replicaPlants) { p.lateCopyListed = true }); first == second {
		t.Errorf("with lateCopyListed and revertTrustsCopy both disks read block 0 as %d", first)
	}
}

// Both members lost the record of X, a write of block 0, and hold Z, a later one of block 1, so neither can prove its copy at Z's
// version. The refill from disk 3 is of that same version and whole. An operator gives the chunk up while the primary holds that
// refill gated: whichever disk leads, and after a restart, X reads back.
func TestAGiveUpBesideARefillOfTheVersionInDoubtTakesTheRefill(t *testing.T) {
	t.Parallel()
	tbl := rtable(1, 1)
	tbl.Pools[0].Replicas = 2
	tbl.Pools[0].PGs[0].Members = []Member{{Disk: 1}, {Disk: 2}, {Disk: 3, Leaving: true}}
	c := unfoundRig{rcluster: newRCluster(t, tbl), ch: chunkIn(pg0, 1, 0)}
	c.acked(c.ch, 7)
	c.until(c.write(pg0, c.ch, core.BlockSize, bytes.Repeat([]byte{9}, core.BlockSize)))
	c.settle()
	c.plant(func(p *replicaPlants) { p.noRecovery = true })
	c.loseTop(1, c.top(1, c.ch))
	c.restart(1)
	c.onto(2, both...)
	c.loseTop(2, c.top(2, c.ch))
	c.restart(2)
	c.plant(func(p *replicaPlants) { p.noRecovery = false })
	c.loseCopies()
	heldReplyTable(c.rcluster, 3, false, both...)
	c.untilGated(0)
	c.cutOff3()
	c.giveUpGated(4)
	c.runFor(6 * RetryAfter)
	if b0, b1 := c.block(0), c.block(1); b0 != 7 || b1 != 9 {
		t.Errorf("after the give-up the blocks read %d and %d, want 7 and 9", b0, b1)
	}
	c.onto(5, Member{Disk: 2}, Member{Disk: 1})
	c.runFor(6 * RetryAfter)
	if b := c.block(0); b != 7 {
		t.Errorf("with disk 2 leading block 0 reads %d, want 7", b)
	}
	c.restart(1)
	c.onto(6, both...)
	c.runFor(6 * RetryAfter)
	if b := c.block(0); b != 7 {
		t.Errorf("with disk 1 leading after a restart block 0 reads %d, want 7", b)
	}
}

// A build before #554 gave the chunk up to X, 7, beside its primary's held refill of Y, 8, and block 1 was written since. The log
// still holds the refill, and this build replays it, before a checkpoint passed it or after: both disks read X.
func TestTheRefillAnOlderBuildDroppedAtAGiveUpIsNotServedAfterARestart(t *testing.T) {
	t.Parallel()
	for _, checkpoint := range []bool{false, true} {
		c := landRig(t, func(p *replicaPlants) { p.lateCopyListed = true })
		c.untilGated(0)
		c.cutOff3()
		c.giveUpGated(4)
		c.runFor(6 * RetryAfter)
		c.write1()
		if checkpoint {
			c.checkpoint1()
		}
		c.plant(func(p *replicaPlants) { p.lateCopyListed = false })
		c.restart(1)
		c.onto(5, both...)
		c.runFor(6 * RetryAfter)
		first := c.block(0)
		c.onto(6, Member{Disk: 2}, Member{Disk: 1})
		c.runFor(6 * RetryAfter)
		if second := c.block(0); first != 7 || second != 7 {
			t.Errorf("checkpoint %v: block 0 reads %d with disk 1 leading and %d with disk 2, want X, 7", checkpoint, first, second)
		}
	}
}
