package disklog_test

import (
	"encoding/binary"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// cutRound submits it, has every write of its round done and no flush, and cuts the power, landing of the
// round's record write the sectors lands accepts, by block from the write's start and sector, and no other.
// It returns that write's first block.
func (h *harness) cutRound(it disklog.Item, lands func(block core.LBA, sector int) bool) (at core.LBA) {
	h.t.Helper()
	h.submit(disklog.Hot, it)
	for _, p := range h.pending {
		if p.act.Kind == core.ActDiskWrite && !isSlotWrite(p.act) {
			at = p.act.LBA
		}
	}
	for len(h.pending) > 0 && h.pending[0].act.Kind == core.ActDiskWrite {
		h.step(0)
	}
	if len(h.pending) != 1 || at == 0 {
		h.t.Fatalf("%d pending, record at LBA %d, the log %v; want the round's flush alone", len(h.pending), at, h.log.Err())
	}
	h.disk.CrashSectors(func(_ int, lba core.LBA, sector int) bool {
		return lba >= at && lba < at+8 && lands(lba-at, sector)
	})
	return at
}

// A power cut lands the first sector of a record's header, which holds its checksum, and not the rest; a
// later round writes the same data at the same place, and a second power cut lands the rest and not its
// first sector. The two halves make the dropped record whole again, at an LSN acknowledged since: nothing
// acknowledged is missing, so the log opens. The header takes two blocks, or one, in a segment the lane had
// open; or the record opens the segment, whose own header lands only the second time.
func TestAHalfLandedHeaderIsNotCompletedByALaterRound(t *testing.T) {
	data := chunkData(2, 1)
	whole := func(h *harness, idx uint32) disklog.Item { return h.whole(idx, 1, data) }
	for _, c := range []struct {
		name   string
		opens  bool
		record func(h *harness, idx uint32) disklog.Item
		// header is the block the record's header starts at, from its write's start.
		header core.LBA
	}{
		{"two blocks", false, whole, 0},
		{"one block", false, func(h *harness, idx uint32) disklog.Item {
			it := h.write(idx, 120, 1)
			copy(h.pool.Bytes(it.Buf), data[:120*core.BlockSize])
			return it
		}, 0},
		{"opening its segment", true, whole, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := slotHarness(t, 4096, 8, testConfig(128))
			if c.opens {
				h.submit(disklog.Cold, h.write(7, 1, 7))
			} else {
				h.submit(disklog.Hot, c.record(h, 2))
			}
			h.run()
			first := func(block core.LBA, sector int) bool { return block == c.header && sector == 0 }
			h.cutRound(c.record(h, 3), first)
			if res := h.reopen(); res.durable != 1 {
				t.Fatalf("opened at LSN %d, want 1", res.durable)
			}
			h.submit(disklog.Cold, h.write(7, 1, 7))
			h.run()
			acked := h.acked()
			if acked != 2 {
				t.Fatalf("acknowledged to LSN %d, want 2", acked)
			}
			h.cutRound(c.record(h, 4), func(block core.LBA, sector int) bool { return !first(block, sector) })
			if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable != acked {
				t.Fatalf("recovered to LSN %d, %v, reporting LSN %d dropped under no header; want LSN %d, the last acknowledged", res.durable, res.err, res.headerless, acked)
			}
		})
	}
}

// Half a header lies in a lane's open segment, and the disk takes no write: recovery fails, as it must erase the half.
// Once the disk takes writes, the log opens with the half erased, and the lane's next round goes on where it lay.
func TestAHalfLandedHeaderIsErased(t *testing.T) {
	h := slotHarness(t, 4096, 8, testConfig(0))
	data := chunkData(2, 1)
	h.submit(disklog.Hot, h.whole(2, 1, data))
	h.run()
	half := h.cutRound(h.whole(3, 1, data), func(block core.LBA, sector int) bool { return block == 0 && sector == 0 })
	refuses := true
	h.disk.Inject(sim.Fault{Effect: sim.FailIO, When: func(op sim.DiskOp, _ *core.Rand) bool { return refuses && op.Kind == core.ActDiskWrite }})
	if res := h.recover(disklog.ModeOpen); res.err == nil {
		t.Fatalf("opened at LSN %d on a disk that takes no write; want an error", res.durable)
	}
	refuses = false
	if res := h.reopen(); res.durable != 1 || !isZeroBlock(h.read(half, 1)) {
		t.Fatalf("opened at LSN %d; want LSN 1 and the half erased", res.durable)
	}
	h.submit(disklog.Hot, h.whole(4, 1, data))
	h.run()
	if ds := h.eventsOf(disklog.Durable); len(ds) != 1 || ds[0].LBA != half {
		t.Fatalf("durable events %+v; want one round, at block %d, where the half lay", ds, half)
	}
}

// Half a header ends the hot lane's segment when no segment is free but the reserve's: recovery erases it, and the
// lane's next round goes on in that segment without waiting for room.
func TestAHalfLandedHeaderOnAFullDiskCostsNoRoom(t *testing.T) {
	cfg := testConfig(0)
	cfg.NoReserve, cfg.Reserve = false, 2
	h := slotHarness(t, 512, 8, cfg)
	for i := 0; disklog.FreeSegments(h.log) > 2; i++ {
		h.put(disklog.Hot, h.write(uint32(i), 120, uint64(i)))
	}
	half := h.cutRound(h.write(50, 120, 50), func(block core.LBA, sector int) bool { return block == 0 && sector == 0 })
	h.reopen()
	held := h.submit(disklog.Hot, h.write(51, 120, 51))
	h.run()
	if ev := h.durableOf(held); h.log.Stalled() || ev.LBA != half+1 {
		t.Fatalf("stalled %v, the write durable at block %d; want it at %d, behind the start's first record, which lies where the half did", h.log.Stalled(), ev.LBA, half+1)
	}
}

// The first sector of a header in a free segment's block 1 names a sequence that a damaged bit, or all of them,
// made too large: the next segment still opens after every one in use.
func TestADamagedSequenceInAHalfHeaderIsNotCountedOn(t *testing.T) {
	for _, seq := range []uint64{1 << 63, 1<<64 - 1} {
		h := slotHarness(t, 16, 16, testConfig(0))
		for i := range uint64(30) {
			h.put(disklog.Hot, h.write(uint32(i), 1, i))
		}
		top := maxSeq(h)
		img := slices.Clone(h.read(h.geo.LBA(1, 1), 1))
		binary.LittleEndian.PutUint64(img[24:], seq)
		h.disk.Put(h.geo.LBA(12, 1), img)
		h.reopen()
		if n := h.log.NextOpenSeq(); n <= top || n >= 1<<32 {
			t.Errorf("a header naming sequence %x: the next segment opens at %x, want past %x, and not past that sequence", seq, n, top)
		}
	}
}

// Two rounds are in flight at commit_depth 2 when the power goes: nothing of the first lands, and of the second only
// its header's first sector. Later rounds of the same sizes and data, and a second cut that lands all but that sector,
// do not make the second whole again, at an LSN acknowledged since.
func TestAHalfLandedHeaderBehindAGapIsNotCompleted(t *testing.T) {
	data := chunkData(2, 1)
	cfg := testConfig(128)
	cfg.CommitDepth = 2
	h := slotHarness(t, 4096, 8, cfg)
	h.put(disklog.Hot, h.whole(2, 1, data))
	h.submit(disklog.Hot, h.whole(3, 1, data))
	h.submit(disklog.Hot, h.whole(4, 1, data))
	var half core.LBA
	for i := len(h.pending) - 1; i >= 0; i-- {
		if a := h.pending[i].act; a.Kind == core.ActDiskWrite {
			if !isSlotWrite(a) {
				half = max(half, a.LBA)
			}
			h.step(i)
		}
	}
	h.disk.CrashSectors(func(_ int, lba core.LBA, s int) bool { return lba == half && s == 0 })
	if res := h.reopen(); res.durable != 1 || !isZeroBlock(h.read(half, 1)) || !isZeroBlock(h.read(half-2, 1)) {
		t.Fatalf("opened at LSN %d, half at %d", res.durable, half)
	}
	h.put(disklog.Hot, h.whole(3, 1, data))
	h.put(disklog.Cold, h.write(7, 1, 7))
	acked := h.acked()
	if acked != 3 {
		t.Fatalf("acknowledged to LSN %d, want 3", acked)
	}
	at := h.cutRound(h.whole(4, 1, data), func(b core.LBA, s int) bool { return b != 0 || s != 0 })
	if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable != acked {
		t.Fatalf("the half at %d, the last round at %d: recovered to LSN %d, %v; want LSN %d", half, at, res.durable, res.err, acked)
	}
}

// A start that must erase half a header past the end, on a disk that takes no write, fails saying what it wrote and
// where, not a bare I/O error.
func TestAStartThatCannotEraseSaysWhere(t *testing.T) {
	h := slotHarness(t, 4096, 8, testConfig(0))
	data := chunkData(2, 1)
	h.submit(disklog.Hot, h.whole(2, 1, data))
	h.run()
	half := h.cutRound(h.whole(3, 1, data), func(block core.LBA, sector int) bool { return block == 0 && sector == 0 })
	h.disk.Inject(sim.Fault{Effect: sim.FailIO, When: func(op sim.DiskOp, _ *core.Rand) bool { return op.Kind == core.ActDiskWrite }})
	if res := h.recover(disklog.ModeOpen); res.err == nil || !strings.Contains(res.err.Error(), fmt.Sprint(half)) {
		t.Fatalf("a start that cannot erase the half at block %d failed with %v; want an error naming the block", half, res.err)
	}
}
