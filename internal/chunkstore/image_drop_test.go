package chunkstore

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A decision whose image entry keeps a version replay held drops a member write above it that waits behind the held
// one, as a listing would (issue 165, seed 536870921222 of TestNoPGServesReadsFromTwoPrimaries: disk 3 held 1.17
// gated, took member write 1.18 behind it, persisted interval 5's image entry at 1.17, then mapped 1.18, and interval
// 9's peering kept 1.18):
//  1. The disk persists interval 4's decision of PG 0 and logs member write 5.1; it restarts, replay holding 5.1.
//  2. Member write 5.2 is logged behind it.
//  3. The disk persists interval 9's decision keeping the chunk at 5.1: an image entry while the store calls its copy
//     an image of 5.1, else a listing, as the replica does.
func TestAnImageEntryDropsAWriteWaitingBehindTheHeldVersionItKeeps(t *testing.T) {
	h := newRecoveryHarness(t)
	a := chunkIn(pg0, 2, 0)
	h.changed = true
	h.sync(h.persist(0, 2, 4, nil))
	h.sync(h.memberWrite(a, 1, 1, MakeVersion(5, 1), 1))
	restart(h)
	h.inv.Off(invUsage)
	h.inv.Off(invPools)
	h.inv.Off(invReads)
	h.memberWrite(a, 2, 1, MakeVersion(5, 2), 2)
	h.settle()
	kept := []ChunkVersion{{Chunk: a, Version: MakeVersion(5, 1)}}
	var list, image []ChunkVersion
	if isImageOf(h.s, a, MakeVersion(5, 1)) {
		image = kept
	} else {
		list = kept
	}
	id := h.id()
	h.s.Persist(&h.ctx, id, testPool, 0, 2, 9, list, image, &h.out)
	h.take()
	h.sync(id)
	peers, _ := h.peerState(0, 2)
	for _, p := range peers {
		if p.Chunk == a && (p.Listed && p.Kept != MakeVersion(5, 1) || !p.Listed && max(p.Whole, p.Logged) > MakeVersion(5, 1)) {
			t.Fatalf("after the decision keeping 5.1 the disk reports %+v: interval 9's peering may keep 5.2", p)
		}
	}
}

// A copy mapped at a version with a member write in flight above it is no image of that version: an image entry would
// leave the write to map above the kept version, so the decision lists the chunk.
//  1. The disk persists interval 4's decision of PG 0 and maps member write 4.1.
//  2. Member write 5.1 is in flight to the log.
//  3. The disk persists interval 9's decision keeping the chunk at 4.1: an image entry while the store calls its copy
//     an image of 4.1, else a listing, as the replica does.
func TestAMappedVersionBelowAWriteInFlightIsNoImage(t *testing.T) {
	h := newRecoveryHarness(t)
	a := chunkIn(pg0, 2, 0)
	h.changed = true
	h.sync(h.persist(0, 2, 4, nil))
	h.sync(h.memberWrite(a, 1, 1, MakeVersion(4, 1), 1))
	h.memberWrite(a, 2, 1, MakeVersion(5, 1), 2)
	kept := []ChunkVersion{{Chunk: a, Version: MakeVersion(4, 1)}}
	var list, image []ChunkVersion
	if isImageOf(h.s, a, MakeVersion(4, 1)) {
		image = kept
	} else {
		list = kept
	}
	id := h.id()
	h.s.Persist(&h.ctx, id, testPool, 0, 2, 9, list, image, &h.out)
	h.take()
	h.sync(id)
	peers, _ := h.peerState(0, 2)
	for _, p := range peers {
		if p.Chunk == a && (p.Listed && p.Kept != MakeVersion(4, 1) || !p.Listed && max(p.Whole, p.Logged) > MakeVersion(4, 1)) {
			t.Fatalf("after the decision keeping 4.1 the disk reports %+v: interval 9's peering may keep 5.1", p)
		}
	}
}

// isImageOf reports whether the store calls its copy of chunk c of PG 0 of 2 an image of version v, as it answers peering.
func isImageOf(s *Store, c core.ChunkID, v uint64) bool {
	ch, _ := s.ix.Chunk(testPool, c)
	return slices.Contains(s.Images(testPool, 0, 2, []ChunkPeer{{Chunk: c, Listed: ch.ListedIn != 0}}, nil), ChunkVersion{Chunk: c, Version: v})
}

// recoveredUnderW2 has disk 1 list X's chunk in interval 2 and log W1, W2 and the recovery under W2, which disk 3 lacks;
// beforeW2 runs once W1 is answered. It returns the chunk and W1's version.
func recoveredUnderW2(t *testing.T, beforeW2 func(*rcluster)) (*rcluster, core.ChunkID, uint64) {
	tbl := rtable(4, 1)
	_, e := tbl.entry(pg0)
	e.Members = []Member{{Disk: 2}, {Disk: 1, Mark: MarkDown}, {Disk: 3}}
	c := newRCluster(t, tbl)
	plantAll(c, func(p *replicaPlants) { p.writeOnLister = true })
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 0, 2, 0x11)
	c.reps[1].plant.noRecovery = true
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 2)
		_, e := t.entry(pg0)
		e.Members = []Member{{Disk: 2}, {Disk: 1}, {Disk: 3}}
	}), true)
	w1 := c.write(pg0, ch, 0, bytes.Repeat([]byte{0x33}, core.BlockSize))
	c.until(w1)
	beforeW2(c)
	c.s.Partition(1, 2, false)
	c.write(pg0, ch, 0, bytes.Repeat([]byte{0x22}, core.BlockSize))
	for range 100_000 {
		if c.listed(0, ch).Version > c.reply(w1).Version || !c.step() {
			break
		}
	}
	c.reps[1].plant.noRecovery = false
	for range 100_000 {
		if c.listed(0, ch).ListedIn == 0 || !c.step() {
			break
		}
	}
	c.runFor(50_000)
	return c, ch, c.reply(w1).Version
}

// A disk whose index maps W1 while its log holds a recovery under W2 lacks what that recovery copied once peering drops W2.
// Disk 1 maps W1, which a checkpoint passes, and restarts, so its replay gates W2 and the recovery, which copied X's block
// 1. Interval 3, led by disk 3, which lacks W2, keeps W1. Disk 1 must be listed and recovered: with it the only disk up,
// both acknowledged writes read. writeOnLister lets W1 and W2 land on disk 1, as in
// TestARecoveryDroppedWithItsVersionLeavesTheCopyLacking.
func TestAMappedVersionBelowADroppedRecoveryIsNoImage(t *testing.T) {
	t.Parallel()
	want := append(bytes.Repeat([]byte{0x33}, core.BlockSize), bytes.Repeat([]byte{0x11}, core.BlockSize)...)
	c, ch, w1 := recoveredUnderW2(t, func(c *rcluster) {
		c.settle()
		for i := range uint32(6) {
			c.call(0, func(ctx *core.Context, r *Replica, _ *ReplicaOutput) { r.st.beginCheckpoint(ctx, true, &r.sout) })
			c.until(c.write(pg0, chunkIn(pg0, 4, 1+i), 0, bytes.Repeat([]byte{0x44}, core.BlockSize)))
			c.runFor(200_000)
		}
	})
	c.s.CrashRandom(0)
	c.s.Restart(0)
	c.runFor(RetryAfter)
	if x := c.listed(0, ch); x.ListedIn != 0 || x.Whole != w1 || x.Recovered <= w1 {
		t.Fatalf("disk 1 %+v: the shape needs it to map W1 (%#x) below its recovery's version", x, w1)
	}
	lead := func(k uint32, ms ...Member) {
		c.publish(c.next(func(t *Table) {
			setInterval(t, pg0, k)
			_, e := t.entry(pg0)
			e.Members = ms
		}), true)
		c.runFor(3 * RetryAfter)
		c.settle()
	}
	reads := func(node int) {
		t.Helper()
		id := c.read(pg0, ch, 0, 2*core.BlockSize, node)
		c.until(id)
		if rp, got := c.reply(id), c.cl.data[id]; rp.Status != StatusOK || !bytes.Equal(got, want) {
			t.Fatalf("disk %d reads %+v, blocks %x, want 33 11", c.ids[node], rp, slices.Compact(slices.Clone(got)))
		}
	}
	lead(3, Member{Disk: 3}, Member{Disk: 1}, Member{Disk: 2, Mark: MarkDown})
	reads(2)
	lead(4, Member{Disk: 1}, Member{Disk: 3, Mark: MarkDown}, Member{Disk: 2, Mark: MarkDown})
	reads(0)
}
