package chunkstore

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// unactivatedRun leads PG 0's chunk through seed 1074126252128 of the fuzzed read run. X is acknowledged on disks 1 to
// 3, W, on block 1, reaches disks 1 and 2 alone and its client hears nothing. Disk 1 persists a decision without disk 3
// that keeps W, and the next table ends that interval before it activates; leave then takes disk 1 out of the lead, and
// disks 2 and 3 drop W. Disk 1 leads again.
func unactivatedRun(t *testing.T, set func(*plants), leave ...Member) (*rcluster, core.ChunkID, core.RequestID) {
	t.Helper()
	c := newRCluster(t, rtable(1, 2))
	set(&c.storePlants)
	for n := range c.reps {
		set(&c.reps[n].Store().plant)
	}
	ch := chunkIn(pg0, 1, 0)
	c.until(c.write(pg0, ch, 0, bytes.Repeat([]byte{0x11}, 3*core.BlockSize)))
	c.settle()
	x := c.newest(0, ch)
	c.s.Partition(0, 2, true)
	w := c.write(pg0, ch, core.BlockSize, bytes.Repeat([]byte{0x22}, core.BlockSize))
	c.runFor(5_000)
	if c.newest(0, ch) == x || c.newest(1, ch) == x || c.newest(2, ch) != x {
		t.Fatal("the shape needs W on disks 1 and 2 alone")
	}
	c.publish(c.next(members(Member{Disk: 1}, Member{Disk: 2}, Member{Disk: 3, Mark: MarkDown})), false)
	c.untilPersisting(0)
	c.publish(c.next(members(Member{Disk: 1}, Member{Disk: 2}, Member{Disk: 3})), false)
	c.s.Partition(0, 1, true)
	c.runFor(50_000)
	if _, e := c.table.entry(pg0); c.reps[0].Store().Decided(testPool, 0, 1) != e.Interval-1 || len(c.reps[0].Store().Unsettled(nil)) == 0 {
		t.Fatal("the shape needs disk 1's decision persisted and W still gated")
	}
	c.hand(c.next(members(leave...)), 1, 2)
	c.runFor(6_000_000)
	c.s.Heal(0, 1)
	c.s.Heal(0, 2)
	return c, ch, w
}

// untilPersisting runs until node n's store was handed a list to persist: a primary's own, a pass or more after it decided.
func (c *rcluster) untilPersisting(n int) {
	c.t.Helper()
	for range 100_000 {
		if c.reps[n].Store().Persisting() > 0 {
			return
		}
		c.step()
	}
	c.t.Fatalf("disk %d was handed no list", n+1)
}

func down1() []Member {
	return []Member{{Disk: 1, Mark: MarkDown}, {Disk: 2}, {Disk: 3}}
}

func ledBy(first uint32) func(*Table) {
	return members(Member{Disk: first}, Member{Disk: first%3 + 1}, Member{Disk: (first+1)%3 + 1})
}

// staysDropped has disk 1 lead the PG again, writes over another block of the chunk if over is set, restarts disk 1, and
// reports whether W's block reads X through disk 1 before and after, through disk 2 next, and on each disk's map.
func staysDropped(t *testing.T, c *rcluster, ch core.ChunkID, over bool) bool {
	t.Helper()
	c.publish(c.next(ledBy(1)), true)
	c.runFor(1_000_000)
	if b := c.readNow(pg0, ch, core.BlockSize, 1)[0]; b != 0x11 {
		t.Fatalf("W's block reads %x while its decision holds, want X's 11", b)
	}
	if over {
		v := c.write(pg0, ch, 2*core.BlockSize, bytes.Repeat([]byte{0x33}, core.BlockSize))
		c.until(v)
		if rp := c.reply(v); rp.Status != StatusOK {
			t.Fatalf("the write over another block: %+v", rp)
		}
		c.settle()
	}
	c.s.CrashRandom(0)
	c.s.Restart(0)
	ok := true
	for _, first := range []uint32{1, 2} {
		c.publish(c.next(ledBy(first)), true)
		c.runFor(5_000_000)
		if b := c.readNow(pg0, ch, core.BlockSize, 1)[0]; b != 0x11 {
			t.Logf("over %v: with disk %d leading after the restart W's block reads %x", over, first, b)
			ok = false
		}
	}
	for d := range c.reps {
		if b := c.diskBlock(d, ch, 1)[0]; b != 0x11 {
			t.Logf("over %v: disk %d holds %x in W's block", over, d+1, b)
			ok = false
		}
	}
	return ok
}

// A write a peering dropped stays dropped on the disk whose persisted decision, never activated, had kept it: after the
// disk restarts, no read returns it and every member holds the same bytes, whether or not the chunk took a write since.
func TestAWriteDroppedAfterAnUnactivatedDecisionKeptItStaysDropped(t *testing.T) {
	t.Parallel()
	for _, over := range []bool{false, true} {
		c, ch, w := unactivatedRun(t, func(*plants) {}, down1()...)
		if !staysDropped(t, c, ch, over) {
			t.Errorf("over %v: the dropped write came back", over)
		}
		if rp, ok := c.cl.replies[w]; ok && rp.Status == StatusOK {
			t.Errorf("over %v: the dropped write was answered %+v", over, rp)
		}
	}
}

func TestImageOverMarkerRevivesTheDroppedWrite(t *testing.T) {
	t.Parallel()
	for _, over := range []bool{false, true} {
		if c, ch, _ := unactivatedRun(t, func(p *plants) { p.imageOverMarker = true }, down1()...); staysDropped(t, c, ch, over) {
			t.Errorf("over %v: imageOverMarker left the write dropped", over)
		}
	}
}

// leftAfterMarker is the store of a primary that persisted decision 3 keeping its gated write Y over X, left the PG
// before the interval activated, and came back in interval 6, whose decision keeps X. It returns what the disk
// reports of the chunk before that decision and after it and a restart, and X and Y.
func leftAfterMarker(t *testing.T, plant bool) (before, after ChunkPeer, x, y uint64) {
	t.Helper()
	h := newHarness(t, testConfig())
	h.s.plant.leftOverMarker = plant
	z := chunk(2)
	h.persist(0, 1, 2, nil)
	x = h.sync(h.memberWrite(z, 0, 4, MakeVersion(2, 1), 0x11))
	h.gated(z, 0, fill(4*core.BlockSize, 0x77), 2)
	h.settle()
	y = h.s.Newest(testPool, z)
	h.sync(h.persist(0, 1, 3, nil))
	if err := h.s.DropLeft(&h.ctx, testPool, z, &h.out); err != nil {
		t.Fatal(err)
	}
	h.take()
	before = leftDropPeer(t, h, 0, 1, z)
	var list []ChunkVersion
	if !leftOff(&before, x) {
		list = []ChunkVersion{{Chunk: z, Version: x}}
	}
	h.sync(h.persist(0, 1, 6, list))
	h.inv.Off(invReplay)
	restart(h)
	return before, leftDropPeer(t, h, 0, 1, z), x, y
}

// The same with the restart as soon as the interval activates, disk 1 listed for X and not refilled yet.
func TestAWriteDroppedAfterAnUnactivatedDecisionStaysDroppedBeforeItsRefill(t *testing.T) {
	t.Parallel()
	c, ch, _ := unactivatedRun(t, func(*plants) {}, down1()...)
	plantAll(c, func(p *replicaPlants) { p.noRecovery = true })
	c.publish(c.next(ledBy(1)), true)
	if l := c.listed(0, ch); l.ListedIn == 0 {
		t.Fatalf("the shape needs disk 1 listed: %+v", l)
	}
	c.s.CrashRandom(0)
	c.s.Restart(0)
	plantAll(c, func(p *replicaPlants) { p.noRecovery = false })
	if !staysDropped(t, c, ch, false) {
		t.Error("the dropped write came back")
	}
}

// A disk that left the PG answers its next peering with what a restart would show, so a decision that dropped the write
// lists the disk and recovery refills it.
func TestALeftDiskReportsAWriteItsLastDecisionKept(t *testing.T) {
	t.Parallel()
	if before, after, x, y := leftAfterMarker(t, false); before.Whole != y || !after.Listed || after.Kept != x {
		t.Fatalf("back in the PG the disk reports %+v, after a decision keeping X %#x and a restart %+v; Y is %#x", before, x, after, y)
	}
}

func TestLeftOverMarkerRevivesTheDroppedWrite(t *testing.T) {
	t.Parallel()
	if before, after, x, y := leftAfterMarker(t, true); before.Whole != x || after.Listed || after.Whole != y {
		t.Fatalf("leftOverMarker: before %+v, after %+v; X %#x, Y %#x", before, after, x, y)
	}
}
