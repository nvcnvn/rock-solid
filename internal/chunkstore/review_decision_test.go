package chunkstore

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// One fault, of one sector or of one block, at the decision's record or its segment's header, at each place of the record in a segment: the
// disk keeps saying the decision, or says loudly that it cannot start.
func TestReviewOneFaultAroundADecision(t *testing.T) {
	t.Parallel()
	seg := uint64(0)
	firsts := 0
	for last := uint16(5); last <= 14; last++ {
		before := 17
		type fault struct {
			segHeader bool
			sector    int // -1: the block's reads fail, -2: the whole block is zeros
		}
		var faults []fault
		for _, sh := range []bool{false, true} {
			for s := -2; s < core.BlockSize/sim.SectorSize; s++ {
				faults = append(faults, fault{sh, s})
			}
		}
		for _, f := range faults {
			geo := disklog.Geometry{SegmentBlocks: 256, SegmentCount: 512}
			h := newRecoveryHarnessOn(t, geo)
			h.inv.Off(invReplay)
			h.inv.Off(invReads)
			h.inv.Off(invAcked)
			h.oracle = nil
			b, v := core.ChunkID{Volume: 1, Inode: 7, Index: 2}, MakeVersion(3, 1)
			h.sync(h.persist(0, 1, 3, nil))
			h.sync(h.numbered(b, 0, 1, v, 1))
			for i := range before {
				n := uint16(14)
				if i == 16 {
					n = last
				}
				h.sync(h.numbered(b, 0, n, v+1+uint64(i), byte(i)))
			}
			h.sync(h.persist(0, 1, 4, []ChunkVersion{{Chunk: b, Version: v + 100}}))
			seg = uint64(geo.SegmentBlocks)
			at, hd := newestRecord(h.disk, seg)
			ok := false
			for _, e := range hd.Entries {
				ok = ok || e.Kind == disklog.EntryDecision && e.Interval == 4
			}
			if !ok {
				t.Fatalf("before %d: the newest record is not the decision", before)
			}
			first := uint64(at)%seg == 1
			if first && f.sector == -1 {
				firsts++
			}
			where := at
			if f.segHeader {
				where = at - core.LBA(uint64(at)%seg)
			}
			switch f.sector {
			case -1:
				h.disk.StickyBad(where, where, sim.FailIO)
			case -2:
				h.disk.Put(where, make([]byte, core.BlockSize))
			default:
				x := h.disk.Read(where, 1)
				clear(x[f.sector*sim.SectorSize : (f.sector+1)*sim.SectorSize])
				h.disk.Put(where, x)
			}
			h.crashIf = nil
			h.disk.Crash(func(int, core.LBA) bool { return false })
			if !h.reopen(disklog.ModeOpen) {
				t.Logf("last %d first %v %+v: refuses to start: %v", last, first, f, h.s.Err())
				continue
			}
			ch, _ := h.s.Index().Chunk(testPool, b)
			if k := h.s.Decided(testPool, 0, 1); (k != 4 || ch.Listed != v+100) && !h.s.LostPG(testPool, 0, 1) {
				t.Errorf("last %d first %v %+v: decided %d listed %#x, not lost", last, first, f, k, ch.Listed)
			}
		}
	}
	t.Logf("%d places first in a segment", firsts/2)
}

// The PG's one up disk loses its record of the interval a table records active, and restarts. X, acknowledged on three disks before, is on it whole.
// Nothing else changes: no new interval first, then one of its own.
func TestReviewALoneDiskThatLostItsActiveDecision(t *testing.T) {
	t.Parallel()
	for _, sectors := range []int{1, 2} {
		for _, next := range []bool{false, true} {
			t.Run(fmt.Sprint(sectors, next), func(t *testing.T) {
				t.Parallel()
				tbl := rtable(1, 1)
				tbl.Pools[0].Replicas = 3
				tbl.Pools[0].PGs[0].Members = []Member{upAs(1), upAs(2), upAs(3)}
				c := unfoundRig{rcluster: newRCluster(t, tbl), ch: chunkIn(pg0, 1, 0)}
				c.acked(c.ch, 7)
				c.s.Partition(0, 2, false)
				c.s.Partition(1, 2, false)
				c.s.Partition(0, 1, false)
				c.interval(2, 0, downAs(1), upAs(2), downAs(3))
				c.runFor(100 * RetryAfter)
				if _, e := c.table.entry(pg0); e.Activated != 2 {
					t.Fatal("no table records interval 2 active")
				}
				c.tearNewest(2, sectors, disklog.EntryDecision)
				c.restart(2)
				if next {
					heldReplyTable(c.rcluster, 3, false, downAs(1), upAs(2), downAs(3))
				}
				c.runFor(100 * RetryAfter)
				st, b := readBlock(c.rcluster, c.ch)
				t.Logf("alone: status %v, first %v; X on disk 2 %#x", st, b[:min(1, len(b))], c.reps[1].Store().newestWhole(testPool, c.ch))
				if st == StatusOK && b[0] != 7 {
					t.Errorf("X, acknowledged, reads as %d", b[0])
				}
				c.s.Heal(0, 1)
				c.s.Heal(0, 2)
				c.s.Heal(1, 2)
				heldReplyTable(c.rcluster, 4, false, upAs(1), upAs(2), upAs(3))
				c.runFor(200 * RetryAfter)
				st, b = readBlock(c.rcluster, c.ch)
				t.Logf("all back: active %v, status %v, first %v", c.active(), st, b[:min(1, len(b))])
				if st == StatusOK && b[0] != 7 {
					t.Errorf("all back: X, acknowledged, reads as %d", b[0])
				}
			})
		}
	}
}
