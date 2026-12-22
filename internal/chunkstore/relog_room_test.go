package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// fillTo writes chunks of their own until the disk has free segments left outside its reserve.
func (x *heldRun) fillTo(free int) {
	for n := uint32(100); x.h.s.Log().FreeOutsideReserve() > free; n++ {
		for off := uint32(0); off < 64*core.BlockSize; off += 16 * core.BlockSize {
			x.h.sync(x.h.write(chunk(n), off, fill(16*core.BlockSize, byte(n)), 0))
		}
	}
}

// A disk filled past its write_limit takes overwrites while a PG leaves a write undecided for as long
// as it would with none held: one held since before the disk filled, one that came once it was full,
// and a quarter and half of a replay window of them. The store logs each again meanwhile at most once per
// segment of the other writes, and all of them in at most twice the bytes of those, headers included; and a
// restart serves every write it acknowledged.
func TestAnUndecidedWriteOnADiskPastItsLimitLeavesOtherWritesRoom(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		// free is the segments outside the reserve the disk is filled to, held the blocks gated once
		// it is, in place of the write held before, 0 for none, punch gates a punch instead, and records is
		// the blocks of the records held.
		free, held int
		punch      bool
		records    uint64
	}{{"held before the disk filled", 10, 0, false, 3}, {"held once it was full", 10, 2, false, 3}, {"a punch held", 10, 2, true, 1}, {"a quarter window held", 14, 2 * 64, false, 3 * 64}, {"half a window held", 17, 4 * 64, false, 3 * 128}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			x := newHeldRun(t)
			x.h.merging = true
			x.fillTo(c.free)
			if c.held > 0 {
				x.h.sync(x.h.persist(0, 1, 3, []ChunkVersion{{Chunk: x.z, Version: x.v}}))
				x.h.settleChunk(x.z, x.v)
				if c.punch {
					x.h.s.Punch(&x.h.ctx, Request{ID: x.h.id(), Pool: testPool, Chunk: x.z, Len: core.BlockSize, Interval: 3, Gated: true}, &x.h.out)
					x.h.take()
					x.h.settle()
				}
				for b := 0; b < c.held && !c.punch; b += 2 {
					x.h.gated(x.z, uint32(b)*core.BlockSize, fill(2*core.BlockSize, 0xa5), 3)
					x.h.settle()
				}
			}
			from, before := x.h.s.writtenBytes(), x.h.s.cl.relog.bytes
			x.writes(t, 500)
			written, again := x.h.s.writtenBytes()-from, x.h.s.cl.relog.bytes-before
			if once := c.records * (written/uint64(x.geo.SegmentBlocks) + core.BlockSize); again > min(once, 2*written) {
				t.Fatalf("%d bytes logged again for %d written, more than %d", again, written, min(once, 2*written))
			}
			x.h.inv.Off(invReplay)
			x.h.disk.Crash(func(int, core.LBA) bool { return false })
			if !x.h.reopen(disklog.ModeOpen) {
				t.Fatalf("the store does not serve after the restart: %v", x.h.s.Err())
			}
			x.checkAcked(t)
		})
	}
}

// On such a disk a held write whose blocks do not read costs a read per segment of other writes at
// most, not one each time the cleaner finds no victim: each counts toward the failing-disk rule.
func TestAnUnreadableHeldWriteOnADiskPastItsLimitIsReadNoOftenerThanASegmentIsWritten(t *testing.T) {
	t.Parallel()
	x := newHeldRun(t)
	x.h.merging = true
	at, reads := x.dataLBA(), 0
	x.h.disk.Inject(sim.Fault{Effect: sim.FailIO, When: func(op sim.DiskOp, _ *core.Rand) bool {
		if covers(op, at) {
			reads++
		}
		return covers(op, at)
	}})
	x.fillTo(10)
	from := x.h.s.writtenBytes()
	for range 500 {
		x.h.write(chunk(1+uint32(x.r.Below(2))), uint32(x.r.Below(16))*4*core.BlockSize, fill(4*core.BlockSize, 1), 0)
		x.h.settle()
	}
	if segments := int((x.h.s.writtenBytes() - from) / (uint64(x.geo.SegmentBlocks) * core.BlockSize)); reads == 0 || reads > segments+1 {
		t.Fatalf("%d reads of the held write over %d segments of other writes", reads, segments)
	}
}
