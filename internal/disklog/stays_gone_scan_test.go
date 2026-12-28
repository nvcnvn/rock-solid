package disklog_test

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// The cold lane's segment is listed with chunk 2's record, the newest there. Two rounds of commit_depth 2 were in flight behind it at a power cut, the
// first without its data, the second whole. The start that dropped both was cut as the mark over the first had landed. At the next, for that start alone,
// chunk 2's header reads as zeros, and the header of the second round as damaged, its LSN among what is. The mark is newer than the segment's newest, so what lies behind
// it is past the end of the log: the start writes over it, and it does not come back beside the write that got its LSN.
func TestARecordDroppedBehindAMarkStaysGone(t *testing.T) {
	cfg := testConfig(0)
	cfg.CommitDepth = 2
	h := slotHarness(t, 1024, 12, cfg)
	h.put(disklog.Cold, h.chunkWrite(1, 0, 1, 1))
	h.put(disklog.Cold, h.chunkWrite(2, 0, 1, 2))
	listed := placesOf(h)[2]
	checkpointAt(t, h, 2)
	h.submit(disklog.Cold, h.chunkWrite(3, 0, 1, 3))
	h.submit(disklog.Cold, h.chunkWrite(4, 0, 120, 4))
	h.stepWrites()
	torn := listed + 2
	h.disk.Crash(func(_ int, l core.LBA) bool { return l != torn+1 })
	if _, cut := h.recoverOnce(disklog.ModeOpen, func(a core.Action) bool {
		if a.Kind != core.ActDiskFsync || a.Settle {
			return false
		}
		h.crashLanding(torn)
		return true
	}); !cut {
		t.Fatal("the first start did not flush what it wrote")
	}
	second := rotted(h.disk.Durable(torn+2), 33, 1)
	second[60] ^= 1
	h.wrong = map[core.LBA][]byte{listed: make([]byte, core.BlockSize), torn + 2: second}
	if res := h.reopen(); !res.doubts(3) || res.holds(4) {
		t.Fatalf("start 2: %v; want chunk 3 in doubt and chunk 4 gone", res)
	}
	h.put(disklog.Hot, h.chunkWrite(90, 0, 1, 90))
	clear(h.wrong)
	h.openWithout(4, 90, 1)
}

// The power goes with one record in flight in a used segment of the cold lane: all of it lands but the first sector of its header, which the others
// rebuild. At the next start alone the segment's own header fails its read, and the start reads the segment in full, where no header without its first
// sector is looked for. The disk opens without the record, and stays so when every read is good again and the LSN is given out once more. A record of an
// earlier use of the segment, left behind it where the drive takes no TRIM, does not show that acknowledged ones go on past it.
func TestARoundWithoutItsFirstSectorInASegmentReadInFullStaysGone(t *testing.T) {
	for _, earlier := range []bool{false, true} {
		h := slotHarness(t, 1024, 12, testConfig(0))
		h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
		h.put(disklog.Cold, h.chunkWrite(2, 0, 1, 2))
		h.put(disklog.Cold, h.chunkWrite(3, 0, 1, 3))
		torn := placesOf(h)[3] + 2
		checkpointAt(t, h, 3)
		h.put(disklog.Hot, h.chunkWrite(4, 0, 1, 4))
		acked := h.log.DurableLSN()
		h.submit(disklog.Cold, h.chunkWrite(80, 0, 1, 80))
		h.stepWrites()
		h.disk.CrashSectors(func(_ int, l core.LBA, s int) bool { return l != torn || s > 0 })
		segment := core.LBA(h.geo.SegmentBlocks)
		if earlier {
			b, err := disklog.AppendRecord(nil, disklog.Record{LogID: h.segmentHeader(uint32(torn / segment)).LogID, Seq: 1, LSN: 1, Offset: uint32(torn%segment) + 20}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			h.disk.Put(torn+20, b)
		}
		heal := h.failReads(torn - torn%segment)
		if res := h.reopen(); res.durable != acked {
			t.Fatalf("start 1: %v; want the log to end at %d", res, acked)
		}
		h.put(disklog.Cold, h.chunkWrite(90, 0, 1, 90))
		heal()
		h.openWithout(80, 90, 1)
	}
}

// The newest record is the first of the cold lane's segment. At the next start alone the segment's header fails its read and the record's reads as zeros, so
// nothing says that a lane opened the segment. The disk opens without the record, and stays so when every read is good again and its LSN is given out once more.
func TestAFirstRecordReadAsZerosUnderAnUnreadHeaderStaysGone(t *testing.T) {
	h := slotHarness(t, 1024, 12, testConfig(0))
	h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
	h.put(disklog.Cold, h.chunkWrite(2, 0, 1, 2))
	first := placesOf(h)[2]
	h.crashLanding()
	heal := h.failReads(first - 1)
	h.wrong = map[core.LBA][]byte{first: make([]byte, core.BlockSize)}
	if res := h.reopen(); res.durable != 1 {
		t.Fatalf("start 1: %v; want the log to end at LSN 1", res)
	}
	h.put(disklog.Hot, h.chunkWrite(90, 0, 1, 90))
	heal()
	clear(h.wrong)
	h.openWithout(2, 90, 1)
}
