package disklog_test

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// roundLog is a log of acknowledged writes of one block, LSN i+1 in lane lanes[i], where LSN mixed holds a Raft round too, whose
// block is bad: rotted, or failing its reads for a while. So is, for a while, the block free past the newest record of each lane of idle.
type roundLog struct {
	healed uint64 // the LSN of a record whose header's parity rotted, which a start sets right
	depth  int
	lanes  string
	mixed  uint64
	rotted bool
	idle   string
	free   core.LBA
	// bad is what fails, was what it held.
	bad  []core.LBA
	was  map[core.LBA][]byte
	blob core.LBA
}

func (p *roundLog) String() string {
	return fmt.Sprintf("commit_depth %d, lanes %s, LSN %d with a round (rotted %v), block %d past the lanes %q unreadable", p.depth, p.lanes, p.mixed, p.rotted, p.free, p.idle)
}

func laneOf(l rune) disklog.Stream {
	if l == 'c' {
		return disklog.Cold
	}
	return disklog.Hot
}

func (p *roundLog) build(t *testing.T) (*harness, diskImage) {
	cfg := testConfig(8)
	cfg.CommitDepth, cfg.ReadDepth = p.depth, 4
	h := slotHarness(t, 64, 12, cfg)
	h.poolBytes = 5 << 20
	for i, l := range p.lanes {
		lsn := uint64(i + 1)
		h.submit(laneOf(l), h.chunkWrite(uint32(i), 0, 1, lsn))
		if lsn == p.mixed {
			h.submit(laneOf(l), h.blob(disklog.BlobRaftEntries, 9, 100, 3))
		}
		// commit_depth rounds in flight have both items of LSN mixed wait, and go out as one record.
		if lsn >= p.mixed || lsn+uint64(p.depth) < p.mixed {
			h.run()
		}
	}
	h.run()
	end := map[rune]core.LBA{}
	for _, ev := range h.eventsOf(disklog.Durable) {
		n := core.LBA(h.record(ev).Layout.Blocks())
		end[rune(p.lanes[ev.LSN-1])] = ev.LBA + n
		if ev.LSN == p.mixed {
			if n != 3 {
				return nil, diskImage{}
			}
			p.blob = ev.LBA + 2
		}
	}
	h.crashLanding()
	if p.healed != 0 {
		h.disk.FlipBit(placesOf(h)[p.healed], core.BlockSize-100, 1)
	}
	p.bad, p.was = nil, map[core.LBA][]byte{}
	if p.rotted {
		h.disk.FlipBit(p.blob, 7, 1)
	} else {
		p.bad = append(p.bad, p.blob)
	}
	for _, l := range p.idle {
		if end[l] == 0 {
			return nil, diskImage{}
		}
		p.bad = append(p.bad, end[l]+p.free)
	}
	for _, b := range p.bad {
		p.was[b] = bytes.Clone(h.disk.Durable(b))
	}
	return h, h.image(nil)
}

// failing has the bad blocks fail their reads until a write lands over them.
func (p *roundLog) failing(h *harness) {
	h.failWhen = func(a core.Action) core.DiskError {
		for _, b := range p.bad {
			if a.Kind == core.ActDiskRead && b >= a.LBA && b < a.LBA+core.LBA(a.Len/core.BlockSize) && bytes.Equal(h.disk.Durable(b), p.was[b]) {
				return core.DiskIO
			}
		}
		return core.DiskOK
	}
}

// check starts the disk to the end, and again after a write to each lane, as a store hosting Raft shards: it opens, and no record but
// LSN mixed is lost.
func (p *roundLog) check(h *harness) error {
	n := uint64(len(p.lanes))
	for start := range uint64(2) {
		res := h.recover(disklog.ModeOpen)
		lost := lostLSNs(res)
		if res.err != nil || res.durable != n+2*start || len(lost) > 1 || len(lost) == 1 && lost[0] != p.mixed {
			return fmt.Errorf("start %d after the cuts: %v; want LSN %d, and none but %d lost", start+1, res, n+2*start, p.mixed)
		}
		h.put(disklog.Hot, h.chunkWrite(200, 0, 1, 200))
		h.put(disklog.Cold, h.chunkWrite(201, 0, 1, 201))
		h.crashLanding()
	}
	return nil
}

// walk starts the log with the power going in every way, and again, its bad blocks failing still or reading well, and checks each disk
// that leaves. It returns how many it checked and the errors.
func (p *roundLog) walk(t *testing.T) (disks int, errs []error) {
	h, im := p.build(t)
	if h == nil {
		return 0, nil
	}
	h.hostsRaft = true
	fails, reads := func() { p.failing(h) }, func() { h.failWhen = nil }
	h.load(im)
	fails()
	if res := h.recover(disklog.ModeOpen); res.err != nil || len(res.lostRecords) == 0 {
		return 0, nil // nothing behind it shows it was acknowledged
	}
	checked := map[[sha256.Size]byte]bool{}
	h.walkCuts(im, fails, func(_ *recovered, how1 string) {
		after := h.image(nil)
		for i, second := range []func(){fails, reads} {
			h.walkCuts(after, second, func(_ *recovered, how2 string) {
				reads()
				if sum := h.image(nil).sum(); !checked[sum] {
					checked[sum], disks = true, disks+1
					if err := p.check(h); err != nil {
						errs = append(errs, fmt.Errorf("%v: the first start %s, the second (blocks read well: %v) %s: %w", p, how1, i == 1, how2, err))
					}
				}
			})
		}
	})
	return disks, errs
}

// lostRound is acknowledged writes at commit_depth 1: LSN 1 in the cold lane, 2 to 4 in the hot one, where LSN 3 holds a Raft round
// too, whose block rots. end is the block past the cold lane's record. The owner hosts Raft shards.
func lostRound(t *testing.T) (h *harness, p roundLog, end core.LBA) {
	p = roundLog{depth: 1, lanes: "chhh", mixed: 3, rotted: true}
	h, _ = p.build(t)
	h.hostsRaft = true
	return h, p, placesOf(h)[1] + 2
}

// The first start reads the header of LSN 3 and not its round, so it can name whose round is lost, and opens. The free block past the idle
// lane fails its reads too, and is written over with a dead header that names LSN 3. Each later start loses LSN 3 again and nothing else,
// also after new writes, and names both blocks as given up: no other record ever was.
func TestARoundLostWithItsHeaderKnownMakesNoFurtherLoss(t *testing.T) {
	h, p, end := lostRound(t)
	h.failReads(end)
	var rec *disklog.Recovery
	h.plant = func(r *disklog.Recovery) { rec = r }
	for start := uint64(1); start <= 4; start++ {
		res := h.reopen()
		if res.durable != 3+start || !slices.Equal(lostLSNs(res), []uint64{3}) {
			t.Fatalf("start %d: %v; want LSN 3 alone lost of %d", start, res, 3+start)
		}
		for _, at := range []core.LBA{end, p.blob} {
			if !slices.Contains(rec.GivenUp(), disklog.LostAt{LSN: 3, LBA: at}) {
				t.Errorf("start %d: given up %+v; want LSN 3 at block %d too", start, rec.GivenUp(), at)
			}
		}
		h.put(disklog.Hot, h.chunkWrite(90, 0, 1, 90))
		h.crashLanding()
	}
}

// The same, and a checkpoint passes LSN 3 for the chunks and not for the halted replica, whose log keeps it: a restart replays from before
// LSN 3, and loses it alone.
func TestARoundAHaltedReplicaPinsIsLostAloneAfterACheckpoint(t *testing.T) {
	h, _, end := lostRound(t)
	h.failReads(end)
	h.reopen()
	checkpointAt(t, h, h.log.DurableLSN(), disklog.CheckpointIndex{Owner: 9, ReplayLSN: 2})
	h.crashLanding()
	for start := 1; start <= 2; start++ {
		if res := h.reopen(); res.replayLSN < 4 || !slices.Equal(lostLSNs(res), []uint64{3}) {
			t.Fatalf("start %d after the checkpoint: %v, the chunks from LSN %d; want LSN 3 alone lost", start, res, res.replayLSN)
		}
		h.crashLanding()
	}
}

// LSN 1 is a Raft round alone, whose block rots. Its header and the newest record's, LSN 5's, fail their reads at a start, which
// calls LSN 1 lost and whose dead header lands over LSN 5 alone when the power goes. Then the header of LSN 1 reads: it held no write, so
// its loss says nothing to the disk's PGs, and the start calls LSN 5 lost as well.
func TestADeadHeaderNamingALostRoundAloneStillHidesARecord(t *testing.T) {
	p := placesLog{depth: 1, lanes: "hccch", bad: []uint64{1, 5}, rotted: 1, raft: 1}
	h, _ := p.build(t)
	p.failing(h)
	if _, crashed := h.recoverOnce(disklog.ModeOpen, func(a core.Action) bool {
		if a.Kind != core.ActDiskFsync || a.Settle {
			return false
		}
		h.crashLanding(p.at[5])
		return true
	}); !crashed {
		t.Fatal("the first start wrote nothing")
	}
	h.failWhen = nil
	if res := h.reopen(); !slices.Equal(lostLSNs(res), []uint64{1, 5}) {
		t.Errorf("%v; want 1 and 5 lost", res)
	}
}

// A store hosting Raft shards opens past a record of a write and a round whose round is bad, whatever free blocks fail their reads with it.
// It opens as well after the power goes at any write or flush of that start, any of them landing, and of the start after it, and loses
// no other record: a start that wrote over a free block and not yet over the bad round would leave a disk that loses a record that never was.
func TestAStartCutPastARoundLostWithItsHeaderLeavesADiskThatOpens(t *testing.T) {
	for _, depth := range []int{1, 2} {
		for lanes := range 1 << 5 {
			var name []byte
			for i := range 5 {
				name = append(name, "hc"[lanes>>i&1])
			}
			t.Run(fmt.Sprintf("%s/%d", name, depth), func(t *testing.T) {
				t.Parallel()
				disks := 0
				for _, idle := range []string{"h", "c"} {
					for _, rotted := range []bool{true, false} {
						for mixed := uint64(3); mixed <= 4; mixed++ {
							p := roundLog{depth: depth, lanes: string(name), mixed: mixed, rotted: rotted, idle: idle}
							n, errs := p.walk(t)
							if disks += n; len(errs) > 0 {
								t.Fatalf("%d of %d disks: %v", len(errs), n, errs[0])
							}
						}
					}
				}
				if disks == 0 {
					t.Error("no start of these logs lost the round")
				}
			})
		}
	}
}

// The walk with one more header, which each start sets right: its write goes out in front of the others and leaves their order as it is.
func TestAHeaderSetRightKeepsTheOrderOfTheWritesOverALostRound(t *testing.T) {
	for _, healed := range []uint64{1, 5} {
		p := roundLog{depth: 1, lanes: "hhhhh", mixed: 3, idle: "h", healed: healed}
		if n, errs := p.walk(t); len(errs) > 0 || n == 0 {
			t.Errorf("LSN %d's header set right, %d of %d disks: %v", healed, len(errs), n, errs)
		}
	}
}
