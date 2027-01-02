package disklog_test

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// rotHeader rots the record header at lba in its first sector, past the fields naming its place,
// so recovery reads it as a header that rotted after it landed rather than as a torn one.
func rotHeader(h *harness, lba core.LBA) { disklogtest.RotHeader(h.disk, lba, 60, 1) }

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

// Regression (issue #341): record 21 ends segment 1 and its chunk block rots; the round in flight
// that opens segment 2 lands record 22, which names 21 durable, and not its segment header. Only the
// scan of segments read in full finds 22, after the lanes end: 21 replays with its block left to the
// read that repairs it, and 22 is erased as a round in flight.
func TestReplayKeepsARecordWhoseRotOnlyAHeaderlessRoundVouchesFor(t *testing.T) {
	for _, effect := range []sim.FaultEffect{sim.FailIO, sim.DamageRead} {
		t.Run(fmt.Sprint(effect), func(t *testing.T) {
			h := formatted(t, gib, testConfig(0))
			h.twoBlockWrites(21)
			h.submit(disklog.Hot, h.chunkWrite(21, 0, 2, 22))
			h.wantTrace("write 128+4 io146", "fsync io147")
			h.step(0)
			h.disk.StickyBad(126, 126, effect)
			h.crashLanding(129, 130, 131)
			place := disklog.Place{LogID: h.logID, Seq: h.segmentSeq(1) + 1, Offset: 1}
			if hdr, err := disklog.DecodeHeader(h.read(129, 63), place, 63, nil); err != nil || hdr.Record.LSN != 22 || hdr.Record.Durable != 21 {
				t.Fatalf("header at 129: %+v %v", hdr.Record, err)
			}
			res := h.recover(disklog.ModeOpen)
			if res.err != nil {
				t.Fatal(res.err)
			}
			h.wantLSNs(res, lsnRange(1, 21))
			if res.erased != 1 || h.disk.StickyBadLeft(126, 126) != 1 {
				t.Fatalf("%d headers erased, bad block left %d", res.erased, h.disk.StickyBadLeft(126, 126))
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

// Two rounds are in flight at once. The next to last record has a bad chunk block and names the write the last one holds, whose header rotted.
// Recovery drops both, and the writes either may have held are in doubt at every start: the last one's through the entry that names its writer.
func TestADroppedRecordPutsTheWriteItOnlyNamesInDoubt(t *testing.T) {
	cfg := testConfig(0)
	cfg.CommitDepth = 2
	h := formatted(t, 1024*core.BlockSize, cfg)
	next := testChunk
	next.Index = 8
	h.submit(disklog.Hot, h.chunkWrite(5, 0, 1, 5))
	h.submit(disklog.Hot, h.chunkWrite(6, 0, 1, 6))
	h.submit(disklog.Hot, h.chunkWrite(7, 0, 1, 7))
	h.submit(disklog.Hot, disklog.Item{Entry: disklog.WriterEntry(1, next, 8, 8, 7, 3, 41, 40)})
	h.round()
	h.submit(disklog.Hot, h.chunkWrite(8, 0, 1, 8))
	h.run()
	evs := h.eventsOf(disklog.Durable)
	names, holds := evs[len(evs)-2], evs[len(evs)-1]
	if at := h.record(holds).Record.Durable; len(names.Entries) != 2 || at != names.LSN-1 {
		t.Fatalf("record %d holds %+v and the next names %d durable, want the write of version 7 and the writer of version 8, both in flight together", names.LSN, names.Entries, at)
	}
	data := names.LBA + core.LBA(names.HeaderBlocks)
	h.disk.StickyBad(data, data, sim.DamageRead)
	rotHeader(h, holds.LBA)
	h.crashLanding()
	for start := range 2 {
		res := h.recover(disklog.ModeOpen)
		if res.err != nil || start == 0 && res.durable != names.LSN-1 {
			t.Fatalf("start %d: %v, durable LSN %d, want %d", start, res.err, res.durable, names.LSN-1)
		}
		for v := uint64(7); v <= 8; v++ {
			if !slices.ContainsFunc(res.doubted, func(e disklog.Entry) bool { return e.Version == v }) {
				t.Errorf("start %d: version %d is not in doubt: %+v", start, v, res.doubted)
			}
		}
	}
}

// A bad record header with durable records after it loses a record no read can find again: replay
// passes it, every record after it replays, and the disk reports the lost record.
func TestReplayPassesABadHeaderBeforeDurableRecords(t *testing.T) {
	for _, effect := range []sim.FaultEffect{sim.DamageRead, sim.FailIO} {
		t.Run(fmt.Sprint(effect), func(t *testing.T) {
			h := rotLog(t)
			if effect == sim.DamageRead {
				rotHeader(h, 9)
			} else {
				h.disk.StickyBad(9, 9, effect)
			}
			h.crashLanding()
			res := h.recover(disklog.ModeOpen)
			if res.err != nil {
				t.Fatal(res.err)
			}
			h.wantLSNs(res, []uint64{1, 3, 4, 5})
			if res.lost != 2 {
				t.Fatalf("lost %d, want 2", res.lost)
			}
		})
	}
}

// The last record, acknowledged durable, has a block that fails its read at the restart. An
// acknowledged record survives, or the disk says it lost one, never ends the log before it with
// nothing said, which a member then reports as never having had the write. No header vouches for
// the record: a chunk block's writes go in doubt, as a slot block's do
// (TestAnUnreadableSlotBlockOfTheLastRecordIsInDoubt), and a blob block's read error fails recovery.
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
		h := rotLog(t)
		h.disk.StickyBad(22, 22, sim.FailIO)
		h.crashLanding()
		res := h.recover(disklog.ModeOpen)
		if res.err != nil {
			t.Fatal(res.err)
		}
		h.wantLSNs(res, lsnRange(1, 4))
		if len(res.doubted) != 1 || res.doubted[0].Version != 5 {
			t.Fatalf("doubted %+v, want the dropped record's write at version 5", res.doubted)
		}
	})
	t.Run("blob block", func(t *testing.T) {
		h := formatted(t, gib, testConfig(0))
		h.put(disklog.Hot, h.chunkWrite(0, 0, 1, 1))
		h.put(disklog.Hot, h.blob(disklog.BlobRaftEntries, 7, 2*core.BlockSize, 2))
		d := h.eventsOf(disklog.Durable)
		check(t, h, 2, d[len(d)-1].LBA+core.LBA(d[len(d)-1].HeaderBlocks)+1)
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
// rot and replays; a bad first or last block of the blob, right after it, loses the record.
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
				if res.err != nil || res.lost != 2 {
					t.Fatalf("recovery: %v, lost %d, replayed %v; want record 2 lost", res.err, res.lost, res.lsns())
				}
				h.wantLSNs(res, []uint64{1, 3, 4, 5, 6})
			})
		}
	}
}

// A record lost mid-log for a bad blob block names its header's entries, the Raft blob's owner
// among them, so its owner can tell whose data it held; one lost for a rotten header names none.
func TestALostRecordNamesItsEntriesOnlyWhenItsHeaderChecked(t *testing.T) {
	for _, header := range []bool{false, true} {
		t.Run(fmt.Sprint("header rotten=", header), func(t *testing.T) {
			h, data := mixedLog(t)
			if header {
				rotHeader(h, data-1)
			} else {
				h.disk.StickyBad(data+1, data+1, sim.DamageRead)
			}
			h.crashLanding()
			res := h.recover(disklog.ModeOpen)
			if res.err != nil || len(res.lostRecords) != 1 || res.lostRecords[0].LSN != 2 {
				t.Fatalf("recovery: %v, lost %+v; want record 2 lost", res.err, res.lostRecords)
			}
			named := slices.ContainsFunc(res.lostRecords[0].Entries, func(e disklog.Entry) bool { return e.IsRaft() && e.Owner == 7 })
			if named == header || header && res.lostRecords[0].Entries != nil {
				t.Fatalf("lost record 2 names %+v", res.lostRecords[0].Entries)
			}
		})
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

// Record 3's header, misplaced, no
// longer names its place, so its LSN is missing with no hole there: what a replay bug or a
// misdirected record leaves, which recovery reports Corrupt. A free block that fails its read
// right after record 1 (block 3 of segment 1) is a hole that hides no record, and alone fails
// recovery with the read error. Together, that hole must not stand for record 3's: holes are
// counted, not matched to the missing LSN's place, so recovery passes LSN 3 as lost, hiding the
// corrupt verdict and dropping the read error.
func TestAHoleElsewhereDoesNotPassAMissingRecordMidLog(t *testing.T) {
	h := rotLog(t)
	misplace(h, 13)
	h.crashLanding()
	wantCorrupt(t, h.recover(disklog.ModeOpen), 3)

	h = rotLog(t)
	h.disk.StickyBad(7, 7, sim.FailIO)
	h.crashLanding()
	if res := h.recover(disklog.ModeOpen); !errors.Is(res.err, core.DiskIO) {
		t.Fatalf("block 7 alone: recovery %v, lost %d; want Disk(Io)", res.err, res.lost)
	}

	h = rotLog(t)
	misplace(h, 13)
	h.disk.StickyBad(7, 7, sim.FailIO)
	h.crashLanding()
	res := h.recover(disklog.ModeOpen)
	t.Logf("both: %v lost %d replayed %v", res.err, res.lost, res.lsns())
	if res.err == nil {
		t.Fatalf("recovery opened with LSN %d lost, replayed %v: block 7's hole passed record 3, which has none", res.lost, res.lsns())
	}
}

// Under commit_depth 2, records 4 and 5 are in flight together, so 5's header does not name 4
// durable; 6's does. 4's header rotted: replay holds 5 until a later header shows 4 lost, not torn,
// rather than end the log at 3 with 5 past it.
func TestReplayHoldsARecordPastAMissingOneUntilALaterHeaderVouches(t *testing.T) {
	cfg := testConfig(0)
	cfg.CommitDepth = 2
	h := formatted(t, gib, cfg)
	for i := range 3 {
		h.put(disklog.Hot, h.chunkWrite(uint32(i), 0, 1, uint64(i+1)))
	}
	for i := 3; i < 5; i++ {
		h.submit(disklog.Hot, h.chunkWrite(uint32(i), 0, 1, uint64(i+1)))
	}
	h.run()
	h.put(disklog.Hot, h.chunkWrite(5, 0, 1, 6))
	var bad core.LBA
	for _, ev := range h.eventsOf(disklog.Durable) {
		if ev.LSN == 4 {
			bad = ev.LBA
		}
	}
	if r := h.record(h.eventsOf(disklog.Durable)[4]); r.Record.LSN != 5 || r.Record.Durable >= 4 {
		t.Fatalf("record 5 names %d durable; want 4 and 5 in flight together", r.Record.Durable)
	}
	rotHeader(h, bad)
	h.crashLanding()
	res := h.recover(disklog.ModeOpen)
	if res.err != nil || res.lost != 4 {
		t.Fatalf("recovery %v, lost %d; want LSN 4 lost", res.err, res.lost)
	}
	h.wantLSNs(res, []uint64{1, 2, 3, 5, 6})
}

// The last record's header fails its checksum, rotted while the node was down, and no header
// vouches for it. Its first sector names its place, and a sector lands whole or not at all: a
// header whose bytes all lie in that sector rotted there if that sector is what fails, and the
// record, which may have been acknowledged, is lost; a failure past that sector, torn or rotted,
// holds nothing of the header, and the record replays.
func TestARottenHeaderOfTheLastAcknowledgedRecordIsNotDropped(t *testing.T) {
	t.Run("sticky", func(t *testing.T) {
		h := rotLog(t)
		h.disk.StickyBad(21, 21, sim.DamageRead)
		h.crashLanding()
		res := h.recover(disklog.ModeOpen)
		if res.err == nil && res.durable < 5 && res.lost == 0 {
			t.Fatalf("recovery ended the log at LSN %d with no error, nothing lost, doubted %v; LSN 5 was acknowledged", res.durable, res.doubted)
		}
	})
	for name, at := range map[string]int{"first sector": 60, "magic": 0, "version": 4, "length": 6, "offset": 13, "log ID": 16, "sequence": 24, "an entry's kind": 56, "padding": 200} {
		t.Run(name, func(t *testing.T) {
			if err := lastHeaderRots(t, at, disklog.Plants{}); err != nil {
				t.Fatal(err)
			}
		})
	}
	t.Run("a round after it", func(t *testing.T) {
		cfg := testConfig(0)
		cfg.CommitDepth = 2
		h := formatted(t, gib, cfg)
		h.twoBlockWrites(3)
		for i := 3; i < 5; i++ {
			h.submit(disklog.Hot, h.chunkWrite(uint32(i), 0, 2, uint64(i+1)))
		}
		h.stepWrites()
		h.crashLanding(74, 75, 76, 77, 78, 79)
		if hdr, err := h.headerAt(77); err != nil || hdr.Record.LSN != 5 || hdr.Record.Durable != 3 {
			t.Fatalf("header at 77: %+v %v", hdr.Record, err)
		}
		disklogtest.RotHeader(h.disk, 74, 60, 1)
		res := h.recover(disklog.ModeOpen)
		if got := res.lsns(); res.err != nil || res.lost != 4 || res.durable != 5 || !slices.Equal(got, []uint64{1, 2, 3, 5}) {
			t.Fatalf("recovery %v replayed %v, lost %d, durable %d; want LSN 4 lost and 5 replayed", res.err, got, res.lost, res.durable)
		}
	})
	t.Run("past the first sector", func(t *testing.T) {
		h := rotLog(t)
		disklogtest.RotHeader(h.disk, 21, sim.SectorSize+100, 1)
		h.crashLanding()
		res := h.recover(disklog.ModeOpen)
		if res.err != nil {
			t.Fatal(res.err)
		}
		h.wantLSNs(res, lsnRange(1, 5))
		if res.lost != 0 {
			t.Fatalf("lost %d", res.lost)
		}
	})
}

// With HeaderRotUnseen (epoch's neg-header-rot-unseen), a rotted magic reads as a torn round's header: the log ends
// before acknowledged LSN 5 without a word.
func TestHeaderRotUnseenDropsTheLastAcknowledgedRecord(t *testing.T) {
	if err := lastHeaderRots(t, 0, disklog.Plants{HeaderRotUnseen: true}); err == nil {
		t.Fatal("the planted bug reported LSN 5 lost")
	}
}

// lastHeaderRots flips a bit of byte at of the header of LSN 5, the log's last record, and reports a restart that does
// not report it lost, at that start and at the next.
func lastHeaderRots(t *testing.T, at int, plants disklog.Plants) error {
	h := rotLog(t)
	h.cfg.Plants = plants
	disklogtest.RotHeader(h.disk, 21, at, 1)
	h.crashLanding()
	res := h.reopen()
	if res.err != nil {
		return res.err
	}
	if got := res.lsns(); res.lost != 5 || res.durable != 5 || !slices.Equal(got, lsnRange(1, 4)) {
		return fmt.Errorf("replayed %v, lost %d, durable %d; want 1 to 4 replayed and LSN 5 lost", got, res.lost, res.durable)
	}
	for i := range 8 {
		h.put(disklog.Hot, h.chunkWrite(uint32(100+i), 0, 1, uint64(100+i)))
	}
	h.crashLanding()
	if res := h.recover(disklog.ModeOpen); res.err != nil || res.lost != 5 || res.durable != 13 {
		return fmt.Errorf("second restart: %v, lost %d, durable %d; want LSN 5 lost again, 13 durable", res.err, res.lost, res.durable)
	}
	return nil
}

// A header marked in doubt lies outside the LSN chain: one whose first sector rots is read as
// torn, not as a lost record, which would peer every PG of the disk as lost at every restart
// while the mark lasts, though the store's index holds its doubt from its next checkpoint on.
func TestARottedDoubtMarkIsNoLostRecord(t *testing.T) {
	for _, at := range []int{60, 0, 13, 200} {
		h := rotLog(t)
		h.disk.StickyBad(22, 22, sim.DamageRead)
		h.crashLanding()
		if res := h.reopen(); res.durable != 4 {
			t.Fatalf("first restart: durable %d, want record 5 dropped and marked", res.durable)
		}
		h.crashLanding()
		disklogtest.RotHeader(h.disk, 21, at, 1)
		if res := h.recover(disklog.ModeOpen); res.err != nil || res.lost != 0 || res.durable != 4 {
			t.Fatalf("byte %d: recovery %v, lost %d, durable %d; want the rotted mark read as torn, 4 durable", at, res.err, res.lost, res.durable)
		}
	}
}

// The last record's header spans sectors, and a crash lands every sector of its round but the
// header's second: a torn round in flight, not rot, so the log ends before it with nothing
// lost.
func TestATornHeaderOfTheLastRecordIsNotLost(t *testing.T) {
	h := formatted(t, 4*gib, testConfig(0))
	for i := range 4 {
		h.put(disklog.Hot, h.chunkWrite(uint32(i), 0, 1, uint64(i+1)))
	}
	d := h.eventsOf(disklog.Durable)
	header := d[len(d)-1].LBA + core.LBA(d[len(d)-1].HeaderBlocks) + 1
	h.submit(disklog.Hot, h.blob(disklog.BlobRaftEntries, 7, 120*core.BlockSize, 5))
	h.stepWrites()
	if hdr, err := h.headerAt(header); err != nil || hdr.Record.LSN != 5 || hdr.Layout.HeaderBytes <= sim.SectorSize {
		t.Fatalf("header at %d: %+v %+v %v", header, hdr.Record, hdr.Layout, err)
	}
	h.disk.CrashSectors(func(_ int, lba core.LBA, s int) bool { return lba != header || s != 1 && s != 7 })
	res := h.recover(disklog.ModeOpen)
	if res.err != nil {
		t.Fatal(res.err)
	}
	h.wantLSNs(res, lsnRange(1, 4))
	if res.lost != 0 {
		t.Fatalf("lost %d", res.lost)
	}
}

// The record holding the newest manifest has a header that fits its first sector and a byte past
// that sector rotted: replay reads such a header as usual, so loading the manifest should too.
func TestAManifestRecordWhoseHeaderRottedPastItsFirstSectorLoads(t *testing.T) {
	h, _, _, _ := usedLog(t)
	pos := h.named()
	hdr := h.record(posEvent(h, pos))
	if hdr.Layout.HeaderBytes > sim.SectorSize {
		t.Skipf("manifest header spans sectors: %d bytes", hdr.Layout.HeaderBytes)
	}
	disklogtest.RotHeader(h.disk, h.geo.LBA(pos.Segment, pos.Block), sim.SectorSize+100, 1)
	h.crashLanding()
	if res := h.recover(disklog.ModeOpen); res.err != nil {
		t.Fatalf("manifest record at LSN %d with a header rotted past its first sector: %v", pos.LSN, res.err)
	}
}

// The last round's header spans sectors and its entries end exactly at byte 512, the end of its first sector: 13
// writes (34 bytes each) and a blob (14) after the 56-byte prelude, and one more write in the second sector. A power
// cut lands every sector of the round but the header's second: a torn round in flight, never acknowledged, so the log
// ends before it with nothing lost, as when the boundary falls anywhere else (TestATornHeaderOfTheLastRecordIsNotLost).
func TestATornHeaderWhoseEntriesEndAtItsFirstSectorIsNotLost(t *testing.T) {
	h := formatted(t, 4*gib, testConfig(0))
	for i := range 4 {
		h.put(disklog.Hot, h.chunkWrite(uint32(i), 0, 1, uint64(i+1)))
	}
	h.submit(disklog.Hot, h.chunkWrite(40, 0, 1, 1))
	for i := range 13 {
		h.submit(disklog.Hot, h.chunkWrite(uint32(10+i), 0, 1, 1))
	}
	h.submit(disklog.Hot, h.blob(disklog.BlobRaftEntries, 7, 100, 3))
	h.submit(disklog.Hot, h.chunkWrite(30, 0, 1, 1))
	for len(h.eventsOf(disklog.Durable)) < 5 {
		h.step(0)
	}
	var header core.LBA
	for _, p := range h.pending {
		if p.act.Kind == core.ActDiskWrite && !isSlotWrite(p.act) {
			header = p.act.LBA
		}
	}
	h.stepWrites()
	hdr, err := h.headerAt(header)
	if err != nil || hdr.Record.LSN != 6 || len(hdr.Entries) != 15 || hdr.Layout.HeaderBytes <= 512 {
		t.Fatalf("header at %d: %+v %+v %d entries %v", header, hdr.Record, hdr.Layout, len(hdr.Entries), err)
	}
	h.disk.CrashSectors(func(_ int, lba core.LBA, s int) bool { return lba != header || s == 0 })
	res := h.recover(disklog.ModeOpen)
	if res.err != nil {
		t.Fatal(res.err)
	}
	if res.lost != 0 {
		t.Fatalf("lost %d: a torn round in flight read as rot", res.lost)
	}
	h.wantLSNs(res, lsnRange(1, 5))
}

// The last record's header spans sectors (a blob of 120 blocks: 120 checksums), its round acknowledged,
// and a bit of its offset, in its first sector, rots. The whole header is on disk, so with the place set back it
// checks against its checksum: rot, not a torn round, and LSN 5 must be reported lost, not dropped.
func TestARottenPlaceOfASpanningLastHeaderIsLost(t *testing.T) {
	h := formatted(t, 4*gib, testConfig(0))
	for i := range 4 {
		h.put(disklog.Hot, h.chunkWrite(uint32(i), 0, 1, uint64(i+1)))
	}
	h.put(disklog.Hot, h.blob(disklog.BlobRaftEntries, 7, 120*core.BlockSize, 5))
	d := h.eventsOf(disklog.Durable)
	header := d[len(d)-1].LBA
	if hdr, err := h.headerAt(header); err != nil || hdr.Record.LSN != 5 || hdr.Layout.HeaderBytes <= 512 {
		t.Fatalf("header at %d: %+v %+v %v", header, hdr.Record, hdr.Layout, err)
	}
	disklogtest.RotHeader(h.disk, header, 13, 1)
	h.crashLanding()
	res := h.recover(disklog.ModeOpen)
	if res.err != nil || res.lost != 5 {
		t.Fatalf("recovery %v, lost %d, durable %d, replayed %v; want acknowledged LSN 5 lost", res.err, res.lost, res.durable, res.lsns())
	}
}

// A bit of the block count of LSN 5's one write entry (byte 87 of its header, the log's last) rots, so the
// entries no longer fit the first sector by their own count, though the header's data block count, in the same
// sector, still says 1: no torn write leaves a sector whose fields disagree, so it rotted, and LSN 5 must be lost.
func TestARottenCountOfTheLastHeaderIsLost(t *testing.T) {
	h := rotLog(t)
	disklogtest.RotHeader(h.disk, 21, 87, 0x80)
	h.crashLanding()
	res := h.recover(disklog.ModeOpen)
	if res.err != nil || res.lost != 5 {
		t.Fatalf("recovery %v, lost %d, durable %d; want acknowledged LSN 5 lost", res.err, res.lost, res.durable)
	}
}

// Records 3 and 4 lie end to end in one segment, records 5 and 6 behind them name both durable, and both headers
// rotted while the node was down. Recovery cannot tell record 3's length, so it searches the rest of the segment for
// the next header; record 4's, rotted too, fails there as it would where record 3 ended. Each rotted header hides its
// own record, so both are lost and 5 and 6 replay, as when the two lie in different segments.
func TestTwoRottedHeadersInARowAreTwoLostRecords(t *testing.T) {
	for name, at := range map[string]int{"first sector": 60, "offset": 13} {
		t.Run(name, func(t *testing.T) {
			h := formatted(t, gib, testConfig(0))
			h.twoBlockWrites(6)
			for lsn, lba := range map[uint64]core.LBA{3: 71, 4: 74} {
				if hdr, err := h.headerAt(lba); err != nil || hdr.Record.LSN != lsn {
					t.Fatalf("header at %d: %+v %v; want LSN %d", lba, hdr.Record, err, lsn)
				}
			}
			h.crashLanding()
			disklogtest.RotHeader(h.disk, 71, 60, 1)
			disklogtest.RotHeader(h.disk, 74, at, 1)
			res := h.recover(disklog.ModeOpen)
			lost := make([]uint64, len(res.lostRecords))
			for i, l := range res.lostRecords {
				lost[i] = l.LSN
			}
			if got := res.lsns(); res.err != nil || !slices.Equal(lost, []uint64{3, 4}) || !slices.Equal(got, []uint64{1, 2, 5, 6}) {
				t.Fatalf("recovery %v replayed %v, lost %v; want 3 and 4 lost, 1, 2, 5 and 6 replayed", res.err, got, lost)
			}
		})
	}
}
