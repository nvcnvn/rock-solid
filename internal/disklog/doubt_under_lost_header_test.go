package disklog_test

import (
	"encoding/binary"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// A start marks a torn round in doubt at block 1 of segment 1 and the lane goes on behind the mark. Once the
// segment's header is lost, a start reads the segment in full and must report the torn write in doubt again, as
// a start with the header intact does.
func TestADoubtMarkUnderALostSegmentHeaderIsStillReported(t *testing.T) {
	h := slotHarness(t, 4096, 8, testConfig(0))
	h.submit(disklog.Hot, h.write(1, 2, 1))
	h.stepWrites()
	h.crashLanding(h.geo.LBA(1, 0), h.geo.LBA(1, 1))
	if res := h.reopen(); len(res.doubted) != 1 {
		t.Fatalf("the torn round: %d writes in doubt, want 1", len(res.doubted))
	}
	h.submit(disklog.Hot, h.write(2, 1, 2))
	h.run()
	h.disk.Put(h.geo.LBA(1, 0), make([]byte, core.BlockSize))
	h.crashLanding()
	res := h.recover(disklog.ModeOpen)
	if mark := h.read(h.geo.LBA(1, 1), 1); string(mark[:4]) != "RSRD" {
		t.Fatalf("block 1 holds %q, not the doubt mark", mark[:4])
	}
	if res.err == nil && len(res.doubted) == 0 {
		t.Fatalf("opened at LSN %d with the doubt mark on the disk and no write in doubt", res.durable)
	}
}

// Segment 1 holds round 1 and, at block 100, a doubt mark an earlier use of the segment left (planted: the
// round's header turned into a mark at another block, of an older sequence). A checkpoint passes round 1, so
// its index holds any doubt the mark stood for. With the header intact no lane reads segment 1; with it lost
// the segment is read in full, and the mark, below the replay floor, must not put its write in doubt either.
func TestAStaleMarkUnderALostSegmentHeaderIsNotReported(t *testing.T) {
	for _, lost := range []bool{false, true} {
		t.Run(map[bool]string{false: "header intact", true: "header lost"}[lost], func(t *testing.T) {
			h := slotHarness(t, 4096, 8, testConfig(0))
			h.submit(disklog.Cold, h.write(1, 1, 1))
			h.run()
			h.checkpointRuns(nil, 0)
			h.nameManifest()
			seq := h.segmentSeq(1)
			if hd, err := h.headerAt(h.geo.LBA(1, 1)); err != nil || hd.Record.LSN != 1 {
				t.Fatalf("segment 1 block 1: %+v %v", hd.Record, err)
			}
			m := h.read(h.geo.LBA(1, 1), 1)
			copy(m, "RSRD")
			binary.LittleEndian.PutUint32(m[12:], 100)
			binary.LittleEndian.PutUint64(m[24:], seq-1)
			disklog.FixRecordCRC(m)
			h.disk.Put(h.geo.LBA(1, 100), m)
			if lost {
				h.disk.Put(h.geo.LBA(1, 0), make([]byte, core.BlockSize))
			}
			h.crashLanding()
			res := h.recover(disklog.ModeOpen)
			if res.err == nil && len(res.doubted) != 0 {
				t.Fatalf("the stale mark put %d writes in doubt: %+v", len(res.doubted), res.doubted)
			}
			if res.err == nil && h.log.Held(1) {
				t.Fatal("segment 1 is held from the cleaner for the stale mark")
			}
		})
	}
}
