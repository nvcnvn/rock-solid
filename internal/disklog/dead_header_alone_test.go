package disklog_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
)

// Three acknowledged records: LSN 1 in the hot lane, LSNs 2 and 3 behind each other in the cold one. LSN 1's header fails its reads at one start and LSN 3's
// rotted, so that start loses both. At the next the dead header of LSN 1 reads as zeros, and nothing else names LSN 1; that of LSN 3 still says every record
// before it was durable. LSN 2 reads well all along: a start replays it, or refuses the disk with nothing written.
func TestADeadHeaderProvesTheRecordsBeforeItThoughOneHasNoPlace(t *testing.T) {
	for _, depth := range []int{1, 2, 4} {
		t.Run(fmt.Sprint("commit_depth ", depth), func(t *testing.T) {
			cfg := testConfig(0)
			cfg.CommitDepth = depth
			h := slotHarness(t, 1024, 12, cfg)
			h.submit(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
			h.submit(disklog.Cold, h.chunkWrite(2, 0, 1, 2))
			h.run()
			h.put(disklog.Cold, h.chunkWrite(3, 0, 1, 3))
			at := placesOf(h)
			h.crashLanding()
			disklogtest.RotHeader(h.disk, at[3], lsnByte, 0x40)
			heal := h.failReads(at[1])
			if one := h.recover(disklog.ModeOpen); one.err != nil || !slices.Equal(lostLSNs(one), []uint64{1, 3}) || !one.holds(2) {
				t.Fatalf("start 1: %v; want LSNs 1 and 3 lost", one)
			}
			heal()
			h.crashLanding()
			h.wrong = map[core.LBA][]byte{at[1]: make([]byte, core.BlockSize)}
			two := h.recover(disklog.ModeOpen)
			clear(h.wrong)
			h.crashLanding()
			three := h.recover(disklog.ModeOpen)
			if two.err == nil && !two.holds(2) || two.err != nil && len(two.wrote) > 0 || three.err != nil || !three.holds(2) {
				t.Errorf("start 2: %v\nstart 3: %v\nchunk 2 was acknowledged and reads well", two, three)
			}
		})
	}
}

// commit_depth 4. LSNs 1 to 3 are acknowledged, LSN 2 in the cold lane, and three rounds are in flight behind LSN 3 at a power cut, whole on the disk. The next
// start cannot read the headers of LSN 2 and of the first round: it loses LSN 2 and leaves a dead header of it at both. At the second start alone LSN 2's own
// one reads as zeros, and the one behind LSN 3 stands for it. Every read is good from then on, and the disk takes one write in the cold lane: each later start opens it,
// with LSN 2 lost.
func TestADeadHeaderBehindALaterRecordStandsForItOnceMoreIsWritten(t *testing.T) {
	cfg := testConfig(0)
	cfg.CommitDepth = 4
	h := slotHarness(t, 1024, 12, cfg)
	h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
	h.submit(disklog.Cold, h.chunkWrite(2, 0, 1, 2))
	h.submit(disklog.Hot, h.chunkWrite(3, 0, 1, 3))
	h.run()
	at := placesOf(h)
	if acked := h.log.DurableLSN(); acked != 3 {
		t.Fatalf("durable up to %d; want 3", acked)
	}
	for i := uint32(80); i < 83; i++ {
		h.submit(disklog.Hot, h.chunkWrite(i, 0, 1, uint64(i)))
	}
	h.stepWrites()
	h.disk.Crash(func(int, core.LBA) bool { return true })
	heal := h.failReads(at[2], at[3]+2)
	lost := []uint64{2}
	if one := h.recover(disklog.ModeOpen); one.err != nil || !slices.Equal(lostLSNs(one), lost) || !one.holds(3) {
		t.Fatalf("start 1: %v; want LSN 2 lost", one)
	}
	heal()
	h.crashLanding()
	h.wrong = map[core.LBA][]byte{at[2]: make([]byte, core.BlockSize)}
	two := h.recover(disklog.ModeOpen)
	clear(h.wrong)
	if two.err == nil {
		h.put(disklog.Cold, h.chunkWrite(90, 0, 1, 90))
	}
	h.crashLanding()
	if three := h.recover(disklog.ModeOpen); three.err != nil || !slices.Equal(lostLSNs(three), lost) || !three.holds(3) {
		t.Fatalf("start 2: %v\nstart 3: %v; want LSN 2 lost and the rest held", two, three)
	}
}

// LSN 2 is in the cold lane, the others in the hot one, those of Raft rounds alone right behind LSN 2. The first start cannot read
// the header of LSN 2 nor the block behind the newest record, and leaves a dead header of LSN 2 at both. At the second alone LSN 2's own one reads as zeros and
// the rounds do not read. However many records then lie between LSN 2 and the dead header that is left, a start that opens leaves a disk each later one opens.
func TestAStartTakesADeadHeaderBehindLaterRecordsOnlyWhereEachLaterOneFindsIt(t *testing.T) {
	for _, tc := range []struct{ rounds, newest uint64 }{{1, 8}, {4, 7}} {
		t.Run(fmt.Sprintf("%d rounds, newest LSN %d", tc.rounds, tc.newest), func(t *testing.T) {
			h := slotHarness(t, 1024, 12, testConfig(0))
			h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
			h.put(disklog.Cold, h.chunkWrite(2, 0, 1, 2))
			for lsn := uint64(3); lsn <= tc.newest; lsn++ {
				if lsn < 3+tc.rounds {
					h.put(disklog.Hot, raftItem(7)(h))
				} else {
					h.put(disklog.Hot, h.chunkWrite(uint32(lsn), 0, 1, lsn))
				}
			}
			at := placesOf(h)
			h.crashLanding()
			heal := h.failReads(at[2], at[tc.newest]+2)
			lost := []uint64{2}
			if one := h.recover(disklog.ModeOpen); one.err != nil || !slices.Equal(lostLSNs(one), lost) {
				t.Fatalf("start 1: %v; want LSN 2 lost", one)
			}
			heal()
			h.crashLanding()
			var rounds []core.LBA
			for i := range tc.rounds {
				rounds = append(rounds, at[3+i]+1)
			}
			heal = h.failReads(rounds...)
			h.wrong = map[core.LBA][]byte{at[2]: make([]byte, core.BlockSize)}
			two := h.recover(disklog.ModeOpen)
			heal()
			clear(h.wrong)
			h.crashLanding()
			if three := h.recover(disklog.ModeOpen); three.err != nil || !slices.Equal(lostLSNs(three), lost) || !three.holds(uint32(tc.newest)) {
				t.Fatalf("start 2: %v\nstart 3: %v; want LSN 2 lost and the rest held", two, three)
			}
		})
	}
}

// commit_depth 2. The hot lane holds LSNs 1, 4 and 6, the cold one LSNs 2, 3 and 5. The first start loses LSN 2, whose header fails its reads, and LSN 5, whose
// header rotted, and reads neither LSN 6 nor the block behind it: a dead header of LSN 5 goes there. Once a write has taken LSN 6, LSN 5's own dead header reads as
// zeros at one start, and the one behind LSN 6 is all that names it. It goes on naming it, though LSN 2 is lost too: each later start opens the disk.
func TestADeadHeaderKeepsTheLSNThatNothingElseNames(t *testing.T) {
	cfg := testConfig(0)
	cfg.CommitDepth = 2
	h := slotHarness(t, 1024, 12, cfg)
	for i, lane := range []disklog.Stream{disklog.Hot, disklog.Cold, disklog.Cold, disklog.Hot, disklog.Cold} {
		h.put(lane, h.chunkWrite(uint32(i+1), 0, 1, uint64(i+1)))
	}
	h.put(disklog.Hot, h.chunkWrite(6, 0, 8, 6))
	at := placesOf(h)
	h.crashLanding()
	disklogtest.RotHeader(h.disk, at[5], lsnByte, 0x40)
	heal := h.failReads(at[2], at[6], at[6]+9)
	lost := []uint64{2, 5}
	if one := h.recover(disklog.ModeOpen); one.err != nil || !slices.Equal(lostLSNs(one), lost) {
		t.Fatalf("start 1: %v; want LSNs 2 and 5 lost", one)
	}
	heal()
	h.put(disklog.Hot, h.chunkWrite(90, 0, 1, 90))
	h.crashLanding()
	h.wrong = map[core.LBA][]byte{at[5]: make([]byte, core.BlockSize)}
	two := h.recover(disklog.ModeOpen)
	clear(h.wrong)
	if two.err != nil {
		t.Fatalf("start 2: %v", two)
	}
	h.put(disklog.Hot, h.chunkWrite(91, 0, 1, 91))
	h.crashLanding()
	if three := h.recover(disklog.ModeOpen); three.err != nil || !slices.Equal(lostLSNs(three), lost) || !three.holds(90) || !three.holds(91) {
		t.Fatalf("start 2: %v\nstart 3: %v; want LSNs 2 and 5 lost and the rest held", two, three)
	}
}

// The header of LSN 1, which a checkpoint covers, has two damaged fields that fit each other and not its checksum: the LSN reads as 65 and the one it names durable
// as 64. The disk lost nothing, so no start refuses it, or asks its owner about it.
func TestTwoRottedFieldsThatFitEachOtherRefuseNoDisk(t *testing.T) {
	h := slotHarness(t, 1024, 12, testConfig(0))
	h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
	h.put(disklog.Hot, h.chunkWrite(2, 0, 1, 2))
	at := placesOf(h)
	checkpointAt(t, h, 2)
	h.put(disklog.Hot, h.chunkWrite(90, 0, 1, 90))
	h.crashLanding()
	disklogtest.RotHeader(h.disk, at[1], lsnByte, 0x40)
	disklogtest.RotHeader(h.disk, at[1], durableByte, 0x40)
	if res := h.recover(disklog.ModeOpen); res.err != nil || !res.holds(90) || res.asked {
		t.Fatalf("%v, the owner asked %v; want the disk open with chunk 90 and no question", res, res.asked)
	}
}
