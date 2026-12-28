package disklog_test

import (
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

type resumeSeen struct{ aside, refused, healed int }

// misreadHeaders has reads of the headers of one or two segments in use fail, or return damage or zeros, until heal: mostly of segments behind the
// replay point, which a start sets aside.
func (h *harness) misreadHeaders(r *core.Rand) (said string, heal func()) {
	var used, behind []uint32
	for s := uint32(1); s < h.geo.SegmentCount; s++ {
		if u, _ := h.log.Usage(s); u.State == disklog.SegmentUsed && h.disk.Durable(h.geo.LBA(s, 0)) != nil {
			used = append(used, s)
			if u.Newest <= h.log.ReplayFloor() {
				behind = append(behind, s)
			}
		}
	}
	var fail []core.LBA
	h.wrong = map[core.LBA][]byte{}
	for range r.Range(1, 2) {
		from := used
		if len(behind) > 0 && r.Chance(5, 6) {
			from = behind
		}
		s := from[r.Below(uint64(len(from)))]
		head := h.geo.LBA(s, 0)
		switch r.Below(3) {
		case 0:
			fail = append(fail, head)
		case 1:
			h.wrong[head] = rotted(h.disk.Durable(head), int(r.Below(52)), 1<<r.Below(8))
		default:
			h.wrong[head] = make([]byte, core.BlockSize)
		}
		said += fmt.Sprintf(" %d", s)
	}
	healReads := h.failReads(fail...)
	return said, func() { healReads(); clear(h.wrong) }
}

// runResume writes a log on two of its lanes, with checkpoints among the writes, and starts it five times, some of which misread segment headers that
// read well at the next. A start that misreads none opens with every acknowledged write; one that does opens so, refuses, or says that it dropped the
// last rounds under no header.
func runResume(t *testing.T, seed uint64, plant func(*disklog.Recovery), seen *resumeSeen) error {
	r := core.NewRand(sim.Salted(seed))
	h := slotHarness(t, core.BlocksPerChunk, 40, mergeConfig(1))
	h.plant = plant
	lanes, v, said := resumeLanes(), uint32(0), ""
	for len(lanes) > 2 {
		i := int(r.Below(uint64(len(lanes))))
		lanes = slices.Delete(lanes, i, i+1)
	}
	acked := map[uint32]uint64{} // the LSN each chunk was acknowledged by, for the lanes whose records replay delivers
	round := func(n uint64) {
		for range n {
			v++
			l := lanes[r.Below(uint64(len(lanes)))]
			l.write(h, v, []uint16{1, 1, 8, 100}[r.Below(4)])
			said += fmt.Sprintf("\nlane %s: chunk %d, LSN %d in segment %d", l.name, v, h.log.DurableLSN(), h.laneOpen(l.name))
			if l.name != "clean" && l.name != "merge 1" {
				acked[v] = h.log.DurableLSN()
			}
			if r.Chance(1, 3) {
				h.checkpointAll()
				said += fmt.Sprintf("\ncheckpoint at LSN %d", h.log.DurableLSN())
			}
		}
	}
	round(r.Range(3, 8))
	for n := range 5 {
		durable, heal, misread := h.log.DurableLSN(), func() {}, r.Chance(1, 2)
		var bad string
		if misread {
			bad, heal = h.misreadHeaders(r)
		}
		h.crashLanding()
		res := h.recover(disklog.ModeOpen)
		said += fmt.Sprintf("\nstart %d, misreading the headers of [%s ]: %v, quarantined %v", n+1, bad, res, res.quarantined)
		if res.err != nil && misread {
			seen.refused++
			heal()
			res, misread = h.recover(disklog.ModeOpen), false
			said += fmt.Sprintf("\nagain, misreading none: %v", res)
		}
		if res.err != nil {
			return fmt.Errorf("a disk that lost nothing is refused: %w%s", res.err, said)
		}
		if misread && res.headerless != 0 && durable-min(res.durable, durable) <= uint64(h.cfg.CommitDepth) {
			durable = min(durable, res.durable)
			maps.DeleteFunc(acked, func(_ uint32, lsn uint64) bool { return lsn > durable })
		}
		if res.durable < durable || len(res.lostRecords) > 0 {
			return fmt.Errorf("opened at LSN %d of %d acknowledged, %d lost%s", res.durable, durable, len(res.lostRecords), said)
		}
		for idx, lsn := range acked {
			if lsn > res.replayLSN && !res.holds(idx) {
				return fmt.Errorf("chunk %d, acknowledged as LSN %d, is gone%s", idx, lsn, said)
			}
		}
		if misread && len(res.quarantined) > 0 {
			seen.aside++
		}
		round(r.Below(5))
		if misread {
			seen.healed++
			heal()
		}
	}
	return nil
}

// A write acknowledged after a start that misread segment headers is there at every later start, however well those read by then.
func TestWritesSinceAStartThatMisreadHeadersAreKept(t *testing.T) {
	t.Parallel()
	var seen resumeSeen
	run := func(seed uint64) {
		if err := runResume(t, seed, nil, &seen); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	}
	seeds.Run(t, 1, 40, run)
	if !seeds.Meet(t, 41, seeds.For(50, 100), func() bool { return seen.aside > 0 && seen.refused > 0 && seen.healed > 0 }, run) {
		t.Fatalf("the seeds missed a case: %+v", seen)
	}
}

// A lane that goes on in a segment older than one a start set aside loses such a write at some seed.
func TestALaneGoingOnBehindASegmentSetAsideIsCaught(t *testing.T) {
	t.Parallel()
	if !seeds.Catch(t, nil, 93, seeds.For(9, 400), func(seed uint64) (bool, error) {
		return runResume(t, seed, disklog.ResumesBehind, &resumeSeen{}) != nil, nil
	}) {
		t.Error("every seed kept every write")
	}
}
