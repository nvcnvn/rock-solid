package disklog_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// rotLog writes five one-block chunk writes, LSNs 1 to 5, on 4-block segments: record n's
// header at block 1 of segment n and its data block after it, so LBA 4n+1 and 4n+2.
func rotLog(t *testing.T) *harness {
	h := formatted(t, 1024*core.BlockSize, testConfig(0))
	for i := range 5 {
		h.put(disklog.Hot, h.chunkWrite(uint32(i), 0, 1, uint64(i+1)))
	}
	return h
}

// A chunk block of a record a later header names durable that fails its read or its checksum
// at replay rotted after it landed: the record replays and the block is left to the read that
// finds it, which repairs it from another member.
func TestReplayKeepsADurableRecordWhoseChunkBlockRotted(t *testing.T) {
	for _, effect := range []sim.FaultEffect{sim.FailIO, sim.DamageRead} {
		t.Run(fmt.Sprint(effect), func(t *testing.T) {
			h := rotLog(t)
			h.disk.StickyBad(10, 10, effect)
			h.crashLanding()
			res := h.recover(disklog.ModeOpen)
			if res.err != nil {
				t.Fatal(res.err)
			}
			h.wantLSNs(res, lsnRange(1, 5))
			if h.disk.StickyBadLeft(10, 10) != 1 {
				t.Fatal("recovery wrote the bad block")
			}
		})
	}
}

// The last record is named durable by no header, so it may be a round in flight whose data
// never landed: a data block of it that fails its checksum ends the log before it, as a torn
// write does, and the block is left as it is.
func TestReplayEndsTheLogAtABadBlockNoHeaderNamesDurable(t *testing.T) {
	h := rotLog(t)
	h.disk.StickyBad(22, 22, sim.DamageRead)
	h.crashLanding()
	res := h.recover(disklog.ModeOpen)
	if res.err != nil {
		t.Fatal(res.err)
	}
	h.wantLSNs(res, lsnRange(1, 4))
	if res.erased != 1 || h.disk.StickyBadLeft(22, 22) != 1 {
		t.Fatalf("%d headers erased, bad block left %d", res.erased, h.disk.StickyBadLeft(22, 22))
	}
	if len(res.doubted) != 1 || res.doubted[0].Kind != disklog.EntryWrite || res.doubted[0].Version != 5 {
		t.Fatalf("doubted %+v, want the dropped record's write at version 5", res.doubted)
	}
}

// A bad record header with durable records after it loses what the record held, which no read
// can find again: the log is corrupt there, or failed for a read error, never ended early.
func TestReplayOfABadHeaderBeforeDurableRecordsFails(t *testing.T) {
	h := rotLog(t)
	h.disk.StickyBad(9, 9, sim.DamageRead)
	h.crashLanding()
	wantCorrupt(t, h.recover(disklog.ModeOpen), 2)

	h = rotLog(t)
	h.disk.StickyBad(9, 9, sim.FailIO)
	h.crashLanding()
	if res := h.recover(disklog.ModeOpen); !errors.Is(res.err, core.DiskIO) {
		t.Fatalf("recovery: %v, want Disk(Io)", res.err)
	}
}

// A bad record header with durable records after it loses a record no read can find again: replay
// passes it, every record after it replays, and the disk reports the lost record.
func TestReplayPassesABadHeaderBeforeDurableRecords(t *testing.T) {
	for _, effect := range []sim.FaultEffect{sim.DamageRead, sim.FailIO} {
		t.Run(fmt.Sprint(effect), func(t *testing.T) {
			h := rotLog(t)
			h.disk.StickyBad(9, 9, effect)
			h.crashLanding()
			res := h.recover(disklog.ModeOpen)
			if res.err != nil {
				t.Fatal(res.err)
			}
			h.wantLSNs(res, []uint64{1, 3, 4, 5})
		})
	}
}

// The last record, acknowledged durable, has a block that fails its read at the restart. An
// acknowledged record survives, or the disk says it lost one: no header vouches for the record,
// so recovery fails on the read error; it never ends the log before it with no error, which a
// member then reports as never having had the write.
func TestAnUnreadableBlockOfTheLastAcknowledgedRecordIsNotDropped(t *testing.T) {
	check := func(t *testing.T, h *harness, last uint64, bad core.LBA) {
		d := h.eventsOf(disklog.Durable)
		if len(d) == 0 || d[len(d)-1].LSN != last {
			t.Fatalf("durable events %+v, want the last at LSN %d", d, last)
		}
		h.disk.StickyBad(bad, bad, sim.FailIO)
		h.crashLanding()
		res := h.recover(disklog.ModeOpen)
		if res.err == nil && res.durable < last {
			t.Fatalf("recovery ended the log at LSN %d with no error; LSN %d was acknowledged", res.durable, last)
		}
	}
	t.Run("chunk block", func(t *testing.T) {
		check(t, rotLog(t), 5, 22)
	})
	t.Run("blob block", func(t *testing.T) {
		h := formatted(t, gib, testConfig(0))
		h.put(disklog.Hot, h.chunkWrite(0, 0, 1, 1))
		h.put(disklog.Hot, h.blob(disklog.BlobRaftEntries, 7, 2*core.BlockSize, 2))
		d := h.eventsOf(disklog.Durable)
		check(t, h, 2, d[len(d)-1].LBA+core.LBA(d[len(d)-1].HeaderBlocks)+1)
	})
	t.Run("slot block", func(t *testing.T) {
		h := slotHarness(t, 4096, 8, testConfig(0))
		h.put(disklog.Hot, h.write(1, 1, 1))
		h.put(disklog.Hot, h.whole(2, 2, chunkData(2, 2)))
		check(t, h, 2, h.geo.SlotLBA(2, 0)+500)
	})
}

// At depth 2, rounds 4 and 5 in flight, record 4's header landed but one of its chunk
// blocks did not, and record 5 landed whole. Record 5 names 3 durable and lies 1 LSN past 4,
// under commit_depth: nothing proves record 4 landed, so it is torn, not rot, and the log ends at 3.
func TestReplayEndsTheLogAtTornDataUnderCommitDepth(t *testing.T) {
	for _, depth := range []int{2, 3} {
		t.Run(fmt.Sprint(depth), func(t *testing.T) {
			cfg := testConfig(0)
			cfg.CommitDepth = depth
			h := formatted(t, gib, cfg)
			h.twoBlockWrites(3)
			for i := 3; i < 5; i++ {
				h.submit(disklog.Hot, h.chunkWrite(uint32(i), 0, 2, uint64(i+1)))
			}
			h.stepWrites()
			h.crashLanding(74, 75, 77, 78, 79)
			if hdr, err := h.headerAt(77); err != nil || hdr.Record.LSN != 5 || hdr.Record.Durable != 3 {
				t.Fatalf("header at 77: %+v %v", hdr.Record, err)
			}
			h.wantLSNs(h.reopen(), lsnRange(1, 3))
		})
	}
}

// mixedLog writes LSN 1, then, queued behind it, record 2 holding a 1-block chunk write and a 2-block blob in one
// round, then LSNs 3 to 6, returning record 2's first data block.
func mixedLog(t *testing.T) (*harness, core.LBA) {
	h := formatted(t, gib, testConfig(0))
	h.submit(disklog.Hot, h.chunkWrite(0, 0, 1, 1))
	h.submit(disklog.Hot, h.chunkWrite(1, 0, 1, 2))
	h.submit(disklog.Hot, h.blob(disklog.BlobRaftEntries, 7, 2*core.BlockSize, 3))
	h.run()
	for i := 3; i <= 6; i++ {
		h.put(disklog.Hot, h.chunkWrite(uint32(i), 0, 1, uint64(i)))
	}
	d := h.eventsOf(disklog.Durable)
	var two *disklog.Event
	for i := range d {
		if d[i].LSN == 2 {
			two = &d[i]
		}
	}
	if two == nil {
		t.Fatalf("no LSN 2 among %+v", d)
	}
	rec := h.record(*two)
	if len(rec.Entries) != 2 || rec.Layout.DataBlocks < 3 {
		t.Fatalf("record 2 holds %+v, layout %+v; want a write and a blob in one record", rec.Entries, rec.Layout)
	}
	return h, two.LBA + core.LBA(two.HeaderBlocks)
}

// A record holding a chunk block and a blob, durable records after it: the bad chunk block is
// rot and replays; the blob's first and last blocks, right after it, are not, and recovery fails.
func TestReplayKeepsRotInAChunkBlockButNotInABlobBlock(t *testing.T) {
	for _, effect := range []sim.FaultEffect{sim.FailIO, sim.DamageRead} {
		t.Run(fmt.Sprintf("%d chunk", effect), func(t *testing.T) {
			h, data := mixedLog(t)
			h.disk.StickyBad(data, data, effect)
			h.crashLanding()
			h.wantLSNs(h.recover(disklog.ModeOpen), lsnRange(1, 6))
		})
		for _, off := range []core.LBA{1, 2} {
			t.Run(fmt.Sprintf("%d blob %d", effect, off), func(t *testing.T) {
				h, data := mixedLog(t)
				h.disk.StickyBad(data+off, data+off, effect)
				h.crashLanding()
				res := h.recover(disklog.ModeOpen)
				var ce *disklog.CorruptError
				if !(errors.As(res.err, &ce) && ce.LSN == 2) && !errors.Is(res.err, core.DiskIO) {
					t.Fatalf("recovery: %v, replayed %v; want Corrupt(LSN 2) or Disk(Io)", res.err, res.lsns())
				}
			})
		}
	}
}

// An unreadable block between two records, in no record's data, fails recovery, even with rot
// claimed in a record before it in the same window.
func TestReplayFailsOnAnUnreadableBlockBetweenRecords(t *testing.T) {
	h := rotLog(t)
	h.disk.StickyBad(10, 11, sim.FailIO)
	h.crashLanding()
	if res := h.recover(disklog.ModeOpen); !errors.Is(res.err, core.DiskIO) {
		t.Fatalf("recovery: %v, replayed %v; want Disk(Io)", res.err, res.lsns())
	}
}
