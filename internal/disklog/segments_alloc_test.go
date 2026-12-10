package disklog_test

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// Segments, which a device's facts read on every answer, allocates nothing on a log with
// chunk slots and Raft blobs sharing a block, the cases TestDeviceFactsAllocateNothing's disk lacks.
func TestSegmentsAllocateNothingWithSlotsAndRaftBlobs(t *testing.T) {
	h := formatted(t, gib, testConfig(0))
	h.submit(disklog.Hot, h.write(1, 1, 1))
	h.submit(disklog.Hot, h.write(0, 1, 1))
	h.submit(disklog.Hot, h.blob(disklog.BlobRaftState, 7, 100, 3))
	h.submit(disklog.Hot, h.blob(disklog.BlobRaftEntries, 7, 100, 2))
	h.run()
	if c := h.log.Segments(); c.RaftBlocks != 1 {
		t.Fatalf("segments %+v, want one Raft blob block", c)
	}
	if n := testing.AllocsPerRun(100, func() { h.log.Segments() }); n != 0 {
		t.Fatalf("Segments allocates %v times with Raft blobs", n)
	}
	s := slotHarness(t, 16384, 5, testConfig(0))
	s.submit(disklog.Hot, s.write(99, 1, 99))
	for i := range uint32(3) {
		s.submit(disklog.Hot, s.whole(i, 1, chunkData(1, 1)))
		s.run()
	}
	if c := s.log.Segments(); c.SlotsInUse != 3 {
		t.Fatalf("segments %+v, want three slots in use", c)
	}
	if n := testing.AllocsPerRun(100, func() { s.log.Segments() }); n != 0 {
		t.Fatalf("Segments allocates %v times with chunk slots", n)
	}
}
