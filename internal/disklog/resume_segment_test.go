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
// opens the new one, and none once a manifest lists the segment set aside.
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
		h.put(disklog.Cold, h.chunkWrite(61, 0, 1, 61))
		if got := disklog.FreeSegments(h.log); got != free {
			t.Errorf("%d segments are free after a write past a manifest that lists the segment set aside, want %d", got, free)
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
