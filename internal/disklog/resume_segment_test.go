package disklog_test

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// laneOpen is the segment the named lane appends to, 0 for none.
func (h *harness) laneOpen(name string) uint32 {
	lanes := h.log.Lanes(nil)
	return lanes[slices.IndexFunc(lanes, func(v disklog.LaneView) bool { return v.Name == name })].Segment
}

// checkpointAll checkpoints everything durable, in a manifest the next round of an ordinary lane names.
func (h *harness) checkpointAll() { h.checkpointAt(h.acked()) }

// checkpointAt is checkpointAll with a manifest that replays from lsn.
func (h *harness) checkpointAt(lsn uint64) {
	h.t.Helper()
	if err := h.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: indexOwner, ReplayLSN: lsn}}); err != nil {
		h.t.Fatal(err)
	}
	if err := h.log.EndCheckpoint(&h.ctx, &h.out); err != nil {
		h.t.Fatal(err)
	}
	h.absorb()
	h.run()
	h.log.NameNewest()
}

// resumeLane is a lane by its name and a write of n blocks to it, or of a whole chunk to a slot.
type resumeLane struct {
	name  string
	write func(h *harness, v uint32, n uint16)
}

func resumeLanes() []resumeLane {
	put := func(s disklog.Stream) func(h *harness, v uint32, n uint16) {
		return func(h *harness, v uint32, n uint16) { h.put(s, h.chunkWrite(v, 0, n, uint64(v))) }
	}
	return []resumeLane{
		{"hot", put(disklog.Hot)},
		{"cold", put(disklog.Cold)},
		{"slot", func(h *harness, v uint32, n uint16) {
			h.put(disklog.Hot, h.whole(v, uint64(v), chunkData(v, uint64(v))))
		}},
		{"clean", func(h *harness, v uint32, n uint16) {
			h.put(disklog.Hot, h.chunkWrite(v, 0, n, uint64(v)))
			evs := h.eventsOf(disklog.Durable)
			h.submitCopy(h.copyItem(v, n, evs[len(evs)-1].LBA+1, uint64(v)))
			h.run()
		}},
		{"merge 1", func(h *harness, v uint32, n uint16) { h.putMerge(1, indexOwner, int(n)*core.BlockSize, uint64(v)) }},
	}
}

// movedOn is a log whose lane l went on to a second segment while its first had room left, all of it behind the replay
// point of a manifest that no segment of the lane names, and the second segment's header.
func movedOn(t *testing.T, l resumeLane) (h *harness, head core.LBA) {
	t.Helper()
	h = slotHarness(t, core.BlocksPerChunk, 24, mergeConfig(1))
	l.write(h, 1, 100)
	first := h.laneOpen(l.name)
	h.checkpointAll()
	for v := uint32(2); h.laneOpen(l.name) == first; v++ {
		l.write(h, v, 100)
	}
	second := h.laneOpen(l.name)
	h.checkpointAll()
	other := disklog.Cold
	if l.name == "cold" {
		other = disklog.Hot
	}
	h.put(other, h.chunkWrite(50, 0, 1, 50))
	if h.named() != h.log.Manifest() || h.laneOpen(l.name) != second {
		t.Fatalf("the manifest is not named, or by lane %s itself", l.name)
	}
	h.crashLanding()
	return h, h.geo.LBA(second, 0)
}

// A lane went on to a second segment while its first had room. One start cannot read the second one's header, which reads well at every
// later start. A write acknowledged between the two starts is there after the second, on every lane.
func TestAWriteAfterAStartThatMisreadALanesNewestHeaderIsKept(t *testing.T) {
	for _, l := range resumeLanes() {
		for _, how := range []string{"fails its read", "is damaged", "reads as zeros"} {
			for _, more := range []bool{false, true} {
				name := l.name + ", its header " + how
				if more {
					name += ", another lane written after"
				}
				t.Run(name, func(t *testing.T) {
					h, head := movedOn(t, l)
					h.wrong = map[core.LBA][]byte{}
					heal := func() { clear(h.wrong) }
					switch how {
					case "fails its read":
						heal = h.failReads(head)
					case "is damaged":
						h.wrong[head] = rotted(h.disk.Durable(head), 8, 1)
					default:
						h.wrong[head] = make([]byte, core.BlockSize)
					}
					one := h.recover(disklog.ModeOpen)
					if one.err != nil {
						t.Fatalf("a disk that lost nothing is refused: %v", one)
					}
					l.write(h, 40, 1)
					acked := h.acked()
					if more {
						h.put(disklog.Hot, h.chunkWrite(51, 0, 1, 51))
						h.put(disklog.Cold, h.chunkWrite(52, 0, 1, 52))
					}
					h.crashLanding()
					heal()
					if two := h.recover(disklog.ModeOpen); two.err != nil || two.durable < acked || len(two.lostRecords) > 0 {
						t.Errorf("LSN %d, acknowledged since a start that misread a header, is gone\nstart 1: %v\nstart 2: %v", acked, one, two)
					}
				})
			}
		}
	}
}

// A header that never reads again costs each lane one segment, however many starts misread it and however often the power cuts the round that
// opens the new one, also where a manifest lists the segment set aside before the lane writes again.
func TestASegmentSetAsideCostsALaneOneSegment(t *testing.T) {
	for _, l := range resumeLanes()[:2] {
		t.Run(l.name, func(t *testing.T) {
			h, head := movedOn(t, l)
			h.failReads(head)
			free := disklog.FreeSegments(h.log)
			start := func() {
				t.Helper()
				if res := h.recover(disklog.ModeOpen); res.err != nil {
					t.Fatal(res)
				}
			}
			stream := map[string]disklog.Stream{"hot": disklog.Hot, "cold": disklog.Cold}[l.name]
			for v := range uint32(4) {
				start()
				h.submit(stream, h.chunkWrite(60+v, 0, 1, uint64(60+v)))
				h.stepWrites()
				opened := h.geo.LBA(h.laneOpen(l.name), 0)
				h.disk.CrashSectors(func(_ int, at core.LBA, _ int) bool { return at == opened })
			}
			for v := range uint32(3) {
				start()
				l.write(h, 70+v, 1)
				h.crashLanding()
			}
			if got := disklog.FreeSegments(h.log); got != free-1 {
				t.Errorf("%d segments are free after seven starts, want %d", got, free-1)
			}
		})
	}
	t.Run("older than the lane's own", func(t *testing.T) {
		h := slotHarness(t, core.BlocksPerChunk, 24, testConfig(0))
		h.put(disklog.Cold, h.chunkWrite(1, 0, 1, 1))
		h.failReads(h.geo.LBA(h.laneOpen("cold"), 0))
		h.put(disklog.Hot, h.chunkWrite(2, 0, 1, 2))
		h.checkpointAll()
		h.put(disklog.Cold, h.chunkWrite(3, 0, 1, 3))
		h.crashLanding()
		if res := h.recover(disklog.ModeOpen); res.err != nil {
			t.Fatal(res)
		}
		free := disklog.FreeSegments(h.log)
		h.put(disklog.Hot, h.chunkWrite(60, 0, 1, 60))
		if got := disklog.FreeSegments(h.log); got != free {
			t.Errorf("%d segments are free after a write of a lane whose own segment is the newer, want %d", got, free)
		}
	})
	t.Run("listed", func(t *testing.T) {
		h, head := movedOn(t, resumeLanes()[1])
		h.failReads(head)
		if res := h.recover(disklog.ModeOpen); res.err != nil {
			t.Fatal(res)
		}
		h.checkpointAll()
		h.put(disklog.Hot, h.chunkWrite(60, 0, 1, 60))
		h.crashLanding()
		if res := h.recover(disklog.ModeOpen); res.err != nil {
			t.Fatal(res)
		}
		free := disklog.FreeSegments(h.log)
		for v := range uint32(4) {
			h.put(disklog.Cold, h.chunkWrite(61+v, 0, 1, uint64(61+v)))
			if got := disklog.FreeSegments(h.log); got != free-1 {
				t.Errorf("%d segments are free after write %d past a manifest that lists the segment set aside, want %d", got, v+1, free-1)
			}
			if v == 1 {
				h.checkpointAll()
			}
			h.crashLanding()
			if res := h.recover(disklog.ModeOpen); res.err != nil {
				t.Fatal(res)
			}
		}
	})
}

// With no segment free, a lane whose segment is older than one set aside takes no write, as on a full disk, though its own has room, and goes on once
// one is.
func TestALaneBehindASegmentSetAsideNeedsAFreeOne(t *testing.T) {
	h, head := movedOn(t, resumeLanes()[1])
	heal := h.failReads(head)
	if res := h.recover(disklog.ModeOpen); res.err != nil {
		t.Fatal(res)
	}
	at := h.acked()
	h.log.SetNoRoom(true)
	h.put(disklog.Cold, h.chunkWrite(60, 0, 1, 60))
	if got := h.acked(); got != at {
		t.Fatalf("LSN %d is acknowledged with no segment free", got)
	}
	h.log.SetNoRoom(false)
	h.put(disklog.Cold, h.chunkWrite(61, 0, 1, 61))
	acked := h.acked()
	h.crashLanding()
	heal()
	if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable != acked || !res.holds(61) {
		t.Errorf("acknowledged to LSN %d: %v", acked, res)
	}
}

// One start misreads a segment's header, sets the segment aside, and a checkpoint says so. The next misreads the one round that names that
// checkpoint, so it begins from the checkpoint before and reads the segment well. What it acknowledges is there at the start after, which reads all.
func TestAWriteAfterAStartThatMissedTheCheckpointOfASetAsideSegmentIsKept(t *testing.T) {
	for writes := uint32(1); writes <= 2; writes++ {
		h := pastSetAside(t, testConfig(0), (*harness).checkpointAll)
		if res := h.recover(disklog.ModeOpen); res.err != nil || res.holds(3) {
			t.Fatalf("start 2: %v", res)
		}
		for v := range writes {
			h.put(disklog.Cold, h.chunkWrite(10+v, 0, 1, 10))
		}
		h.crashLanding()
		clear(h.wrong)
		if res := h.recover(disklog.ModeOpen); res.err != nil || !res.holds(9+writes) {
			t.Errorf("%d acknowledged writes, the last is gone: %v", writes, res)
		}
	}
}

// One start misreads the header of a lane's newest segment and sets it aside, and a checkpoint lists it so before the lane writes again. The next start
// reads every block well, and the lane takes a write. The start after misreads the one round that names the checkpoint, begins from the one before, and
// replays the lane from the segment set aside: it finds the write, or says that something is missing, and the next one, which reads well, has it.
func TestAWriteOfALaneBehindAListedSegmentSetAsideIsNotMissedUnsaid(t *testing.T) {
	for _, l := range resumeLanes() {
		t.Run(l.name, func(t *testing.T) {
			h, head := movedOn(t, l)
			h.wrong = map[core.LBA][]byte{head: make([]byte, core.BlockSize)}
			if res := h.recover(disklog.ModeOpen); res.err != nil || len(res.quarantined) != 1 {
				t.Fatalf("start 1: %v", res)
			}
			h.checkpointAll()
			other, name := disklog.Cold, "cold"
			if l.name == "cold" {
				other, name = disklog.Hot, "hot"
			}
			h.put(other, h.chunkWrite(60, 0, 1, 60))
			round := h.geo.LBA(h.laneOpen(name), 0)
			h.crashLanding()
			clear(h.wrong)
			if res := h.recover(disklog.ModeOpen); res.err != nil || !res.holds(60) {
				t.Fatalf("start 2: %v", res)
			}
			l.write(h, 61, 1)
			acked := h.acked()
			h.crashLanding()
			h.wrong = map[core.LBA][]byte{round: make([]byte, core.BlockSize), round + 1: make([]byte, core.BlockSize)}
			if res := h.recover(disklog.ModeOpen); res.err == nil && res.durable < acked && len(res.lostRecords) == 0 {
				t.Errorf("start 3 misses LSN %d, acknowledged, and says nothing: %v", acked, res)
			}
			clear(h.wrong)
			h.crashLanding()
			if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable < acked || len(res.lostRecords) > 0 {
				t.Errorf("start 4 reads every block well, and LSN %d is gone: %v", acked, res)
			}
		})
	}
}

// pastSetAside is the disk before start 2: the cold lane's segment, which reads well again, is set aside by a checkpoint only one round names, and that
// round, the start of a new segment, reads as zeros.
func pastSetAside(t *testing.T, cfg disklog.Config, checkpoint func(h *harness)) *harness {
	t.Helper()
	h := slotHarness(t, core.BlocksPerChunk, 24, cfg)
	h.put(disklog.Cold, h.chunkWrite(1, 0, 1, 1))
	aside := h.geo.LBA(h.laneOpen("cold"), 0)
	h.checkpointAll()
	h.put(disklog.Hot, h.chunkWrite(2, 0, 1, 2))
	h.crashLanding()
	h.setAside(aside, checkpoint)
	return h
}

// setAside starts the disk with the segment header at head misread, takes a checkpoint, and has the one round that names it land and read as zeros.
func (h *harness) setAside(head core.LBA, checkpoint func(h *harness)) {
	h.t.Helper()
	h.wrong = map[core.LBA][]byte{head: rotted(h.disk.Durable(head), 8, 1)}
	if res := h.recover(disklog.ModeOpen); res.err != nil || len(res.quarantined) != 1 {
		h.t.Fatalf("start 1: %v", res)
	}
	checkpoint(h)
	h.submit(disklog.Hot, h.chunkWrite(3, 0, 1, 3))
	h.stepWrites()
	round := h.geo.LBA(h.laneOpen("hot"), 0)
	h.disk.CrashSectors(func(int, core.LBA, int) bool { return true })
	h.wrong = map[core.LBA][]byte{round: make([]byte, core.BlockSize), round + 1: make([]byte, core.BlockSize)}
}

// keepsNext starts the disk without the round that names the newest checkpoint, and again with it: a write between the two is kept.
func (h *harness) keepsNext(s disklog.Stream) {
	h.t.Helper()
	if res := h.recover(disklog.ModeOpen); res.err != nil || res.holds(3) {
		h.t.Fatalf("start 2: %v", res)
	}
	h.put(s, h.chunkWrite(10, 0, 1, 10))
	h.crashLanding()
	clear(h.wrong)
	if res := h.recover(disklog.ModeOpen); res.err != nil || !res.holds(10) {
		h.t.Errorf("an acknowledged write is gone: %v", res)
	}
}

// The same where the checkpoint takes more than one record.
func TestASetAsideSegmentIsReadFromEachPieceOfItsCheckpoint(t *testing.T) {
	h := pastSetAside(t, testConfig(3), func(h *harness) {
		var indexes []disklog.CheckpointIndex
		for i := range uint32(200) {
			indexes = append(indexes, disklog.CheckpointIndex{Owner: indexOwner + i, ReplayLSN: h.acked()})
		}
		before := h.acked()
		if err := h.log.BeginCheckpoint(indexes); err != nil {
			t.Fatal(err)
		}
		if err := h.log.EndCheckpoint(&h.ctx, &h.out); err != nil {
			t.Fatal(err)
		}
		h.absorb()
		h.run()
		h.log.NameNewest()
		if h.log.DurableLSN() < before+3 {
			t.Fatalf("the checkpoint took %d records", h.log.DurableLSN()-before)
		}
	})
	h.keepsNext(disklog.Cold)
}

// The segment was free, with old records in it, when a start misread its header and set it aside: no lane opens it either.
func TestAFreeSegmentANewerCheckpointSetAsideIsNotOpened(t *testing.T) {
	h := slotHarness(t, core.BlocksPerChunk, 24, testConfig(0))
	h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
	for v := uint32(20); v < 23; v++ {
		h.checkpointAll()
		h.put(disklog.Hot, h.chunkWrite(v, 0, 1, uint64(v)))
	}
	reopened, free := h.freeBehind(), h.freeBehind()
	h.checkpointAll()
	h.put(disklog.Hot, h.chunkWrite(24, 0, 1, 24))
	h.crashLanding()
	if h.laneOpen("hot") != reopened || free == 0 {
		t.Fatalf("segment %d is not free, or the hot lane is not in %d", free, reopened)
	}
	h.setAside(h.geo.LBA(free, 0), (*harness).checkpointAll)
	h.keepsNext(disklog.Cold)
}

// Replay may read a checkpoint older than the loaded one that lists a segment as set aside. The loaded one lists it free, and a lane that opened it since goes on in it.
func TestAnOlderCheckpointSetsNoSegmentAside(t *testing.T) {
	h := slotHarness(t, core.BlocksPerChunk, 24, testConfig(0))
	h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
	aside, floor := h.laneOpen("hot"), h.acked()
	next := func(v uint32) {
		h.checkpointAt(floor)
		h.put(disklog.Hot, h.chunkWrite(v, 0, 1, uint64(v)))
	}
	next(2)
	if err := h.log.Quarantine(aside); err != nil {
		t.Fatal(err)
	}
	next(3)
	if u, _ := h.log.Usage(aside); h.log.AddLive(aside, -int(u.Live)) != nil || h.log.Free(&h.ctx, aside, &h.out) != nil {
		t.Fatal("the segment set aside is not freed")
	}
	h.absorb()
	next(4)
	h.put(disklog.Cold, h.chunkWrite(5, 0, 1, 5))
	if h.laneOpen("cold") != aside {
		t.Fatalf("the cold lane opened segment %d, not %d", h.laneOpen("cold"), aside)
	}
	h.crashLanding()
	if res := h.recover(disklog.ModeOpen); res.err != nil || len(res.quarantined) > 0 || !res.holds(3) || h.laneOpen("cold") != aside {
		t.Errorf("quarantined %v, the cold lane in segment %d, not %d: %v", res.quarantined, h.laneOpen("cold"), aside, res)
	}
}

// The lane went on to the segment set aside while the one before had room. A start that missed the checkpoint, and cannot read that segment's first
// record, does not go back to the one before either: the next may miss the checkpoint too, and read the record, where its replay of the lane begins.
func TestALaneDoesNotGoBackBehindASegmentANewerCheckpointSetAside(t *testing.T) {
	for _, l := range resumeLanes()[:2] {
		t.Run(l.name, func(t *testing.T) {
			h, head := movedOn(t, l)
			h.setAside(head, (*harness).checkpointAll)
			h.wrong[head+1] = make([]byte, core.BlockSize)
			if res := h.recover(disklog.ModeOpen); res.err != nil {
				t.Fatalf("start 2: %v", res)
			}
			delete(h.wrong, head+1)
			l.write(h, 61, 1)
			h.crashLanding()
			if res := h.recover(disklog.ModeOpen); res.err != nil || !res.holds(61) {
				t.Errorf("start 3: an acknowledged write is gone: %v", res)
			}
		})
	}
}

// The same where the checkpoint is an edit of the one before.
func TestASetAsideSegmentIsReadFromAnEdit(t *testing.T) {
	h := slotHarness(t, 64, 200, testConfig(8))
	for v := range uint32(100) {
		h.put(disklog.Cold, h.chunkWrite(100+v, 0, 6, 1))
		h.put(disklog.Hot, h.chunkWrite(300+v, 0, 6, 1))
	}
	aside := h.geo.LBA(h.laneOpen("cold"), 0)
	h.checkpointAll()
	h.put(disklog.Hot, h.chunkWrite(2, 0, 1, 2))
	h.crashLanding()
	h.setAside(aside, func(h *harness) {
		h.checkpointAll()
		if n := len(h.readChain(posEvent(h, h.log.Manifest())).bodies); n != 2 {
			t.Fatalf("the checkpoint is a chain of %d", n)
		}
	})
	h.keepsNext(disklog.Cold)
}

// With no block misread, a power cut behind a checkpoint costs no segment: every lane goes on where it was.
func TestAPowerCutBehindACheckpointSetsNoSegmentAside(t *testing.T) {
	h := slotHarness(t, core.BlocksPerChunk, 24, testConfig(0))
	for v := range uint32(3) {
		h.put(disklog.Hot, h.chunkWrite(20+v, 0, 1, 1))
		h.put(disklog.Cold, h.chunkWrite(30+v, 0, 1, 1))
		h.checkpointAll()
	}
	hot, cold := h.laneOpen("hot"), h.laneOpen("cold")
	h.crashLanding()
	if res := h.recover(disklog.ModeOpen); res.err != nil || len(res.quarantined) > 0 || h.laneOpen("hot") != hot || h.laneOpen("cold") != cold {
		t.Errorf("quarantined %v, lanes in segments %d and %d, not %d and %d: %v", res.quarantined, h.laneOpen("hot"), h.laneOpen("cold"), hot, cold, res)
	}
}

// As TestAWriteAfterAStartThatMissedTheCheckpointOfASetAsideSegmentIsKept, with a second checkpoint that ended, or never did, or before which the segment was freed.
func TestASegmentStaysSetAsideBehindASecondCheckpoint(t *testing.T) {
	begin := func(h *harness) {
		if err := h.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: indexOwner, ReplayLSN: h.acked()}}); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("ended", func(t *testing.T) {
		pastSetAside(t, testConfig(0), func(h *harness) { h.checkpointAll(); h.checkpointAll() }).keepsNext(disklog.Cold)
	})
	t.Run("never ended", func(t *testing.T) {
		pastSetAside(t, testConfig(0), func(h *harness) { h.checkpointAll(); begin(h) }).keepsNext(disklog.Cold)
	})
	t.Run("freed before", func(t *testing.T) {
		h := pastSetAside(t, testConfig(0), func(h *harness) {
			h.checkpointAll()
			for s := uint32(1); s < h.geo.SegmentCount; s++ {
				if u, _ := h.log.Usage(s); u.State == disklog.SegmentQuarantined {
					h.put(disklog.Hot, h.chunkWrite(5, 0, 1, 5)) // names the first checkpoint
					if h.log.AddLive(s, -int(u.Live)) != nil || h.log.Free(&h.ctx, s, &h.out) != nil {
						t.Fatal("not freed")
					}
					h.absorb()
				}
			}
			h.checkpointAll()
		})
		if res := h.recover(disklog.ModeOpen); res.err != nil || !res.holds(5) && res.replayLSN < 4 {
			t.Fatalf("start 2: %v", res)
		}
		h.put(disklog.Cold, h.chunkWrite(10, 0, 1, 10))
		h.crashLanding()
		clear(h.wrong)
		if res := h.recover(disklog.ModeOpen); res.err != nil || !res.holds(10) {
			t.Errorf("an acknowledged write is gone: %v", res)
		}
	})
}
