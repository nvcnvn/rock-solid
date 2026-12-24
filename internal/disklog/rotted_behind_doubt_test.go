package disklog_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
)

// commit_depth 1 and 2, acknowledged writes. The data of the last but one, LSN 3, rots, and so does the header of the newest, LSN 4, in its
// entries, its LSN or the LSN it names durable. LSN 4 went out once LSN 3 was durable, and a power cut leaves no such header, so a start calls
// both lost, and so do the starts after it, also behind a new write. LSN 3 may be a Raft round.
func TestARottedNewestHeaderBehindBadDataIsNotSilent(t *testing.T) {
	for _, depth := range []int{1, 2} {
		for _, lanes := range []string{"hhhh", "hhhc", "hhch"} {
			for _, raft := range []uint64{0, 3} {
				for _, at := range []int{60, lsnByte, lsnByte + 16} {
					t.Run(fmt.Sprintf("%d/%s/raft %d/byte %d", depth, lanes, raft, at), func(t *testing.T) {
						p := placesLog{depth: depth, lanes: lanes, rotted: 3, raft: raft}
						h, _ := p.build(t)
						disklogtest.RotHeader(h.disk, p.at[4], at, 1)
						res := h.reopen()
						if !slices.Equal(res.lsns(), []uint64{1, 2}) || !slices.Equal(lostLSNs(res), []uint64{3, 4}) {
							t.Fatalf("start 1: %v; want 3 and 4 lost", res)
						}
						h.put(disklog.Hot, h.chunkWrite(90, 0, 1, 90))
						for start := 2; start <= 3; start++ {
							h.crashLanding()
							if res := h.reopen(); !slices.Equal(res.lsns(), []uint64{1, 2, 5}) || !slices.Equal(lostLSNs(res), []uint64{3, 4}) {
								t.Fatalf("start %d: %v; want 3 and 4 lost and the new write", start, res)
							}
						}
					})
				}
			}
		}
	}
}

// The same with a header of LSN 3 that runs past its first sector and rots there, which looks like a torn one: the start calls it lost all the
// same, as the rotted header of LSN 4 went out after it was durable.
func TestARottedNewestHeaderBehindATornOneIsNotSilent(t *testing.T) {
	h := slotHarness(t, 1024, 16, testConfig(0))
	h.put(disklog.Hot, h.chunkWrite(0, 0, 1, 1))
	h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 2))
	h.put(disklog.Hot, h.chunkWrite(2, 0, 200, 3))
	h.put(disklog.Hot, h.chunkWrite(3, 0, 1, 4))
	at := placesOf(h)
	h.crashLanding()
	disklogtest.RotHeader(h.disk, at[3], 700, 1)
	disklogtest.RotHeader(h.disk, at[4], 60, 1)
	h.wantLost(4, 3, 4)
}

// The header of LSN 2, the last of its lane, rots in an entry and in the LSN it names durable, which then reads as one far past the log's end. Nothing agrees with
// that LSN, so it proves nothing: behind the replay point nothing is lost, and in front of it LSN 2 alone, as with the entry rotted by itself.
func TestAFarDurableLSNInARottedHeaderProvesNothing(t *testing.T) {
	for _, passed := range []bool{false, true} {
		for high := range 8 {
			h := slotHarness(t, 64, 16, testConfig(8))
			for i, l := range "hchhhh" {
				h.put(laneOf(l), h.chunkWrite(uint32(i), 0, 1, uint64(i+1)))
			}
			at, lost := placesOf(h)[2], []uint64{2}
			if passed {
				lost = nil
				checkpointAt(t, h, 6)
				h.put(disklog.Hot, h.chunkWrite(200, 0, 1, 7))
			}
			durable := h.log.DurableLSN()
			h.crashLanding()
			disklogtest.RotHeader(h.disk, at, 60, 1)
			disklogtest.RotHeader(h.disk, at, lsnByte+16+high, 5)
			t.Logf("behind the replay point %v, byte %d", passed, high)
			startsLosing(t, h, 3, durable, lost...)
		}
	}
}
