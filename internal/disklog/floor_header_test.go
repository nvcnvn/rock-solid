package disklog_test

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
)

// LSN 1, a write alone in its lane, is behind the checkpoint, and every later read of its block checks against the checksums in its header. LSN 4
// opened a segment whose header chunk data has replaced, so nothing shows where it lay. A start whose reads of LSN 1's header fail, for a moment or
// because it rotted, must not take that place for LSN 4's and write over it: the manifest's table says that the segment holds nothing so new.
func TestALossElsewhereLeavesTheHeaderOfARecordBehindTheCheckpoint(t *testing.T) {
	for _, bad := range []string{"unread", "rotted"} {
		h := slotHarness(t, 1024, 12, testConfig(0))
		h.put(disklog.Cold, h.chunkWrite(0, 0, 1, 1))
		checkpointAt(t, h, 1)
		h.put(disklog.Hot, h.chunkWrite(1, 0, 120, 2))
		for i := uint32(2); uint64(placesOf(h)[h.log.DurableLSN()])%1024 != 1 || i < 4; i++ {
			h.put(disklog.Hot, h.chunkWrite(i%16, 0, 120, uint64(i+1)))
		}
		lost := h.log.DurableLSN()
		at := placesOf(h)
		h.put(disklog.Cold, h.chunkWrite(20, 0, 1, 90))
		h.crashLanding()
		h.disk.Put(at[lost]-1, chunkData(3, 3)[:4096])
		if bad == "rotted" {
			disklogtest.RotHeader(h.disk, at[1], 60, 1)
		}
		was := bytes.Clone(h.disk.Durable(at[1]))
		if bad == "unread" {
			h.failReads(at[1])
		}
		res := h.recover(disklog.ModeOpen)
		t.Logf("%s: LSN %d gone from %d, LSN 1 at %d: %v", bad, lost, at[lost], at[1], res)
		if now := h.disk.Durable(at[1]); !bytes.Equal(now, was) {
			t.Errorf("%s: the start, which found LSNs %v lost, wrote over the header of LSN 1", bad, lostLSNs(res))
		}
	}
}

// The cold lane's segment took LSN 2 after the checkpoint whose table names LSN 1 its newest. LSN 2's header fails its reads, and LSN 1's reads well, fails too or
// is zeros. Each way LSN 2 has its own place there, so the disk opens with it lost, and the start leaves LSN 1's place, whose block
// the index sends reads to, as it was.
func TestARecordBehindTheTableOfItsSegmentHasItsOwnPlace(t *testing.T) {
	for _, one := range []string{"reads", "unread", "zeros"} {
		h := slotHarness(t, 1024, 12, testConfig(0))
		h.put(disklog.Cold, h.chunkWrite(0, 0, 1, 1))
		checkpointAt(t, h, 1)
		h.put(disklog.Cold, h.chunkWrite(1, 0, 1, 2))
		lost := h.log.DurableLSN()
		h.put(disklog.Hot, h.chunkWrite(2, 0, 1, 3))
		at, durable := placesOf(h), h.log.DurableLSN()
		h.crashLanding()
		if at[lost] != at[1]+2 {
			t.Fatalf("LSN %d at %d, LSN 1 at %d; want them one behind the other", lost, at[lost], at[1])
		}
		if one == "zeros" {
			h.disk.Put(at[1], make([]byte, 4096))
		}
		was := bytes.Clone(h.disk.Durable(at[1]))
		if one == "unread" {
			h.inUse = []core.LBA{at[1], at[1] + 1}
			h.failReads(at[1], at[lost])
		} else {
			h.failReads(at[lost])
		}
		startsLosing(t, h, 3, durable, lost)
		if !bytes.Equal(h.disk.Durable(at[1]), was) {
			t.Errorf("LSN 1 %s: a start wrote over its place", one)
		}
	}
}
