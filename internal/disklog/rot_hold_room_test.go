package disklog_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

func reserveConfig(segments uint32) disklog.Config {
	cfg := testConfig(0)
	cfg.NoReserve, cfg.Reserve = false, segments
	return cfg
}

// stepOpening completes the write in flight that opens a segment, and returns the segment.
func (h *harness) stepOpening() uint32 {
	h.t.Helper()
	i := slices.IndexFunc(h.pending, func(p pendingIO) bool {
		return p.act.Kind == core.ActDiskWrite && uint64(p.act.LBA)%uint64(h.geo.SegmentBlocks) == 0
	})
	if i < 0 {
		h.t.Fatalf("no write in flight opens a segment: %v", h.pending)
	}
	seg := uint32(uint64(h.pending[i].act.LBA) / uint64(h.geo.SegmentBlocks))
	h.step(i)
	return seg
}

// endHold wants the checkpoint the start asked for to finish, and segment seg let go once a second one, whose replay
// starts past the start's first record, is named.
func (h *harness) endHold(seg uint32) {
	h.t.Helper()
	for range 2 {
		h.checkpointRuns(nil, 0)
		h.log.NameNewest()
		h.put(disklog.Hot, h.write(0, 1, 9000))
	}
	if h.log.CheckpointDue() || h.log.Held(seg) {
		h.t.Fatalf("after two checkpoints, each named: checkpoint due %v, segment %d held %v, free %d", h.log.CheckpointDue(), seg, h.log.Held(seg), h.log.FreeSegments())
	}
}

// 1365's chunk block is rotted and a mark in segment 2 vouches for it. The power goes in each checkpoint after a start,
// once its first record landed and its segment's header did not, more often than the disk has segments. The next
// start still finds the checkpoint a segment, and the hold ends.
func TestPowerCutsInTheCheckpointLeaveItASegmentToEndAMarksHold(t *testing.T) {
	h := markVouchedStart(t, reserveConfig(3))
	for cut := range 2 * h.geo.SegmentCount {
		if err := h.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: runOwner, ReplayLSN: h.acked()}}); err != nil {
			t.Fatal(err)
		}
		if err := h.log.EndCheckpoint(&h.ctx, &h.out); err != nil {
			t.Fatal(err)
		}
		h.absorb()
		h.lookNow()
		if h.log.FreeSegments() == 0 && len(h.pending) == 0 {
			t.Fatalf("power cut %d: the checkpoint finds no free segment", cut)
		}
		seg := h.stepOpening()
		h.disk.Crash(func(_ int, lba core.LBA) bool { return lba > h.geo.LBA(seg, 0) && lba < h.geo.LBA(seg+1, 0) })
		h.wantPrefix(h.reopen(), lsnRange(1, 1365))
	}
	h.endHold(2)
	h.crashLanding()
	if res := h.reopen(); res.err != nil || res.durable < 1365 {
		t.Fatalf("start after the checkpoint: recovered to %d, %v", res.durable, res.err)
	}
}

// Ordinary rounds fill the disk to its reserve. The round opening the last segment outside it lands with no segment
// header, and the record before it rots, so the start holds that segment: the reserve still takes the checkpoint.
func TestADiskFullToItsReserveEndsAMarksHold(t *testing.T) {
	const reserve = 3
	h := slotHarness(t, 4096, 8, reserveConfig(reserve))
	n := uint32(0)
	write := func() disklog.Item {
		n++
		return h.chunkWrite(n, 0, 2, uint64(n))
	}
	for h.log.FreeSegments() > reserve+1 {
		h.put(disklog.Hot, write())
	}
	for {
		h.submit(disklog.Hot, write())
		if h.log.FreeSegments() == reserve {
			break
		}
		h.run()
	}
	seg := h.stepOpening()
	evs := h.eventsOf(disklog.Durable)
	last := evs[len(evs)-1]
	rot := h.geo.LBA(last.Segment, h.record(last).Record.Offset+1)
	h.disk.StickyBad(rot, rot, sim.DamageRead)
	h.crashLanding(h.geo.LBA(seg, 1), h.geo.LBA(seg, 2), h.geo.LBA(seg, 3))
	if res := h.reopen(); res.err != nil || res.durable != last.LSN {
		t.Fatalf("recovered to %d, %v, want %d", res.durable, res.err, last.LSN)
	}
	h.endHold(seg)
}

// After the start a round of 200 blocks, whose header spans sectors, is torn where it opens its segment: of its header
// only the first sector lands. 1365 is still kept.
// The start is an older release's: the first record of one now opens that segment, and vouches for 1365 itself.
func TestATornHeaderAfterTheStartLeavesTheMarkThatVouchesForARottedRecord(t *testing.T) {
	h := markVouchedStart(t, older(testConfig(0)))
	h.submit(disklog.Hot, h.chunkWrite(40, 0, 200, 50))
	at := h.geo.LBA(h.stepOpening(), 1)
	h.disk.CrashSectors(func(_ int, lba core.LBA, s int) bool { return lba == at && s == 0 })
	h.wantPrefix(h.reopen(), lsnRange(1, 1365))
}

// Two rounds land with no segment header: 1366 in segment 2, begun while 1365 was in flight, names 1364 durable, and
// 1367 in segment 3 names 1365, whose chunk block then rots. After the start a slot write's data lands without its
// record. 1365 is still kept: the mark over 1367 is the one the start left alone.
func TestTheMarkHeldIsOneThatVouchesForTheRottedRecord(t *testing.T) {
	cfg := testConfig(0)
	cfg.CommitDepth = 3
	h := slotHarness(t, 4096, 8, cfg)
	h.twoBlockWrites(1364)
	h.submit(disklog.Hot, h.chunkWrite(1364, 0, 2, 1365))
	h.submit(disklog.Cold, h.chunkWrite(1365, 0, 2, 1366))
	for h.acked() < 1365 {
		h.step(slices.IndexFunc(h.pending, func(p pendingIO) bool { return p.act.LBA != h.geo.LBA(2, 0) }))
	}
	h.submit(disklog.Hot, h.chunkWrite(1366, 0, 2, 1367))
	h.stepOpening()
	h.stepOpening()
	h.disk.StickyBad(h.geo.LBA(1, 4094), h.geo.LBA(1, 4094), sim.DamageRead)
	h.disk.Crash(func(_ int, lba core.LBA) bool { return lba != h.geo.LBA(2, 0) && lba != h.geo.LBA(3, 0) })
	h.wantPrefix(h.reopen(), lsnRange(1, 1365))
	h.submit(disklog.Hot, h.whole(30, 30, chunkData(30, 30)))
	data := slices.IndexFunc(h.pending, func(p pendingIO) bool { return p.act.Len == core.ChunkSize })
	if data < 0 {
		t.Fatalf("no slot write in %v", h.trace)
	}
	at := h.pending[data].act.LBA
	h.step(data)
	h.disk.Crash(func(_ int, lba core.LBA) bool { return lba >= at && lba < at+core.BlocksPerChunk })
	h.wantPrefix(h.reopen(), lsnRange(1, 1365))
}

// 1364 and 1365 go out together. 1366 opens segment 2 with 1364 durable and 1367 segment 3 with 1365 durable, neither
// segment header lands, and 1364's chunk block rots. After the start a slot write's data lands without its record and
// 1365's chunk block rots too. Both are still kept: the mark held names the newest LSN durable that any mark does.
func TestTheMarkHeldNamesTheNewestRecordAnyMarkVouchesFor(t *testing.T) {
	cfg := testConfig(0)
	cfg.CommitDepth = 3
	h := slotHarness(t, 4096, 8, cfg)
	h.twoBlockWrites(1363)
	h.submit(disklog.Hot, h.chunkWrite(1363, 0, 2, 1364))
	h.submit(disklog.Hot, h.chunkWrite(1364, 0, 2, 1365))
	durable := func(lsn uint64, but core.LBA) {
		for h.acked() < lsn {
			h.step(slices.IndexFunc(h.pending, func(p pendingIO) bool { return p.act.LBA != but }))
		}
	}
	durable(1364, h.geo.LBA(1, 4093))
	h.submit(disklog.Cold, h.chunkWrite(1365, 0, 2, 1366))
	durable(1365, h.geo.LBA(2, 0))
	h.submit(disklog.Hot, h.chunkWrite(1366, 0, 2, 1367))
	if a, b := h.stepOpening(), h.stepOpening(); a+b != 5 {
		t.Fatalf("segments %d and %d opened, want 2 and 3", a, b)
	}
	h.disk.StickyBad(h.geo.LBA(1, 4091), h.geo.LBA(1, 4091), sim.DamageRead)
	h.disk.Crash(func(_ int, lba core.LBA) bool { return lba != h.geo.LBA(2, 0) && lba != h.geo.LBA(3, 0) })
	h.wantPrefix(h.reopen(), lsnRange(1, 1365))
	h.submit(disklog.Hot, h.whole(30, 30, chunkData(30, 30)))
	data := slices.IndexFunc(h.pending, func(p pendingIO) bool { return p.act.Len == core.ChunkSize })
	if data < 0 {
		t.Fatalf("no slot write in %v", h.trace)
	}
	at := h.pending[data].act.LBA
	h.step(data)
	h.disk.StickyBad(h.geo.LBA(1, 4094), h.geo.LBA(1, 4094), sim.DamageRead)
	h.disk.Crash(func(_ int, lba core.LBA) bool { return lba >= at && lba < at+core.BlocksPerChunk })
	h.wantPrefix(h.reopen(), lsnRange(1, 1365))
}

// 1365's chunk block is rotted and the mark over 1366 vouches for it. That mark lies in segment 2, whose header one start
// misread as zeros and the next reads again; with two, another mark over 1366 lies in segment 3, and a slot write's data
// lands on whichever is free. Then a round of the hot lane, 200 blocks, tears in its header. 1365 is still kept.
func TestALaneDoesNotGoOnOverTheMarkHeld(t *testing.T) {
	for _, marks := range []int{1, 2} {
		t.Run(fmt.Sprint(marks), func(t *testing.T) {
			h := slotHarness(t, 4096, 8, testConfig(0))
			h.twoBlockWrites(1365)
			h.submit(disklog.Hot, h.chunkWrite(1365, 0, 2, 1366))
			h.step(0)
			h.disk.StickyBad(h.geo.LBA(1, 4094), h.geo.LBA(1, 4094), sim.DamageRead)
			h.crashLanding(h.geo.LBA(2, 0), h.geo.LBA(2, 1), h.geo.LBA(2, 2), h.geo.LBA(2, 3))
			head := slices.Clone(h.read(h.geo.LBA(2, 0), 1))
			h.disk.Put(h.geo.LBA(2, 0), make([]byte, core.BlockSize))
			h.wantPrefix(h.reopen(), lsnRange(1, 1365))
			if marks == 2 {
				h.submit(disklog.Cold, h.chunkWrite(1366, 0, 2, 1366))
				seg := h.stepOpening()
				h.crashLanding(h.geo.LBA(seg, 1), h.geo.LBA(seg, 2), h.geo.LBA(seg, 3))
			}
			h.disk.Put(h.geo.LBA(2, 0), head)
			h.disk.Flush()
			h.wantPrefix(h.reopen(), lsnRange(1, 1365))
			if marks == 2 {
				h.submit(disklog.Hot, h.whole(30, 30, chunkData(30, 30)))
				i := slices.IndexFunc(h.pending, func(p pendingIO) bool { return p.act.Len == core.ChunkSize })
				at := h.pending[i].act.LBA
				h.step(i)
				h.disk.Crash(func(_ int, lba core.LBA) bool { return lba >= at && lba < at+core.BlocksPerChunk })
				h.wantPrefix(h.reopen(), lsnRange(1, 1365))
			}
			h.submit(disklog.Hot, h.chunkWrite(40, 0, 200, 50))
			at := h.pending[0].act.LBA
			if uint64(at)%uint64(h.geo.SegmentBlocks) == 0 {
				at++
			}
			h.step(0)
			h.disk.CrashSectors(func(_ int, lba core.LBA, s int) bool { return lba == at && s == 0 })
			h.wantPrefix(h.reopen(), lsnRange(1, 1365))
		})
	}
}
