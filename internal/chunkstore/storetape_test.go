package chunkstore

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// storeTape records a store harness's run on a tape, at the harness's action count, all as steps
// of node 0: the cleaner's passes and rests, the log's stalls, the writes failed with NoSpace, the
// checkpoints, the run's crashes, recoveries and rebuilds, and, as a step of segment s on segmentStep(s) at size 0,
// each fall in a segment's live blocks.
type storeTape struct {
	*sim.Tape
	idle, stalled, ckpt bool
	passes              int
	answered            int
	live                map[uint32]uint32
	// restedAt is when the cleaner last rested, phaseAt when the run last crashed, recovered or
	// rebuilt.
	restedAt, phaseAt core.Tick
}

// segmentStep is the tape's inode of segment s: no chunk hash is that small and that high.
func segmentStep(s uint32) uint64 { return 1<<62 | uint64(s) }

// tapeOn has h record its run on a tape.
func (h *harness) tapeOn() {
	if tapesOff {
		return
	}
	h.tape = &storeTape{Tape: sim.NewTapeOn(func() core.Tick { return core.Tick(h.executed) }), live: map[uint32]uint32{}}
}

// phase records a crash, recovery or rebuild, where a failure's default slice starts.
func (h *harness) phase(what string) {
	if h.tape != nil {
		h.tape.phaseAt = core.Tick(h.executed)
		h.tape.Record(0, 0, 0, "%s", what)
	}
}

// noteStore records what changed in the store's cleaner, log and segments since the last step.
func (h *harness) noteStore() {
	t := h.tape
	if t == nil || !h.s.Serving() {
		return
	}
	for ; t.answered < len(h.order); t.answered++ {
		if id := h.order[t.answered]; errors.Is(h.replies[id].Err, disklog.ErrNoSpace) {
			t.Record(0, 0, 0, "write %d fails with NoSpace", id)
		}
	}
	if idle := h.s.cleanerIdle(); idle != t.idle {
		t.idle = idle
		if idle {
			t.restedAt = core.Tick(h.executed)
			t.Record(0, 0, 0, "the cleaner rests at durable LSN %d, %d segments free", h.s.log.DurableLSN(), h.s.log.FreeSegments())
		} else {
			t.Record(0, 0, 0, "the cleaner wakes")
		}
	}
	if n := h.s.CleanStats().Passes; n > t.passes {
		t.passes = n
		if len(h.s.cl.passes) > 0 {
			t.Record(0, 0, 0, "the cleaner takes victims %v", h.s.cl.passes[len(h.s.cl.passes)-1].victims)
		}
	}
	if c := h.s.checkpointing; c != t.ckpt {
		t.ckpt = c
		if c {
			t.Record(0, 0, 0, "a checkpoint begins: %d segments free", h.s.log.FreeSegments())
		} else {
			t.Record(0, 0, 0, "the checkpoint ends")
		}
	}
	if st := h.s.log.Stalled(); st != t.stalled {
		t.stalled = st
		if st {
			t.Record(0, 0, 0, "the log stalls for room: %d segments free, %d in flight, %d queued", h.s.log.FreeSegments(), h.s.log.InFlight(), h.s.log.Queued())
		} else {
			t.Record(0, 0, 0, "the log's stall ends")
		}
	}
	for seg := uint32(1); seg < h.s.sb.Geometry.SegmentCount; seg++ {
		u, _ := h.s.Log().Usage(seg)
		if u.Live < t.live[seg] {
			t.Record(segmentStep(seg), 0, 0, "segment %d holds %d live blocks, was %d", seg, u.Live, t.live[seg])
		}
		t.live[seg] = u.Live
	}
}

// victimFacts is what a failure about segment seg as a victim names: its falls in live blocks and
// the store's steps, from the cleaner's last rest or the run's last phase, whichever is later.
func (h *harness) victimFacts(seg uint32) sim.Facts {
	f := h.storeFacts()
	f.Inode, f.Sizes = segmentStep(seg), []uint64{0}
	if h.tape != nil {
		f.From = max(f.From, h.tape.restedAt)
	}
	return f
}

// storeFacts is what a store's failure names by default: the store's steps since the run's last
// crash, recovery or rebuild.
func (h *harness) storeFacts() sim.Facts {
	f := sim.Facts{Nodes: []int{0}, To: core.Tick(h.executed)}
	if h.tape != nil {
		f.From = h.tape.phaseAt
	}
	return f
}

// sliced is err followed by the steps of h's tape its facts name, or the store's default ones.
func (h *harness) sliced(err error) error {
	if h.tape == nil {
		return err
	}
	f := h.storeFacts()
	return slicedOn(h.tape.Tape, err, &f)
}

// A tape only records: the cleaner crash run takes the same schedule with it as without it.
func TestTapeKeepsCleanerSchedules(t *testing.T) {
	for seed := range uint64(40) {
		abRun(t, func() string {
			var slot *bool
			if slotSeed(seed, 16) {
				slot = new(bool)
			}
			h, freed, err := cleanerCrashLog(t, seed, plants{}, disklog.Plants{}, slot)
			return fmt.Sprintf("seed %d err %v executed %d freed %d stats %+v lsn %d index %x", seed, err != nil, h.executed, freed, h.s.CleanStats(), h.s.log.DurableLSN(), sha256.Sum256([]byte(fmt.Sprint(dumpIndex(h.s.Index())))))
		})
	}
}
