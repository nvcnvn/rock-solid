package disklog_test

import (
	"bytes"
	"encoding/binary"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// [property] Rounds with chunk slot writes keep the disk log's trace rules on a node of the
// scheduler: whole chunks, small writes and slots freed at random, at commit_depth 1 to 3, with
// completions in random order, give one DiskFsync per round, which follows both of a slot round's
// writes, and report a round durable only once a flush covered both.
func TestSlotRoundsKeepTheTraceRules(t *testing.T) {
	t.Parallel()
	var slotWrites int
	seeds.Run(t, 1, 20, func(seed uint64) {
		r := core.NewRand(seed)
		cfg := testConfig(r.Range(4, 64))
		cfg.CommitDepth = int(r.Range(1, 3))
		h := schedHarness(t, seed, 16*gib, 48<<20, cfg)
		h.run()
		data := chunkData(1, 1)
		for range 400 {
			switch {
			case r.Chance(1, 4) && h.log.Queued()+h.log.InFlight() < 6:
				h.submit(disklog.Hot, h.whole(uint32(r.Below(16)), r.Uint64(), data))
			case r.Chance(1, 4):
				h.submit(disklog.Stream(r.Below(2)), h.write(uint32(r.Below(16)), uint16(r.Range(1, 2)), r.Uint64()))
			case r.Chance(1, 4):
				if inUse := h.log.SlotsInUse(nil); len(inUse) > 0 {
					if err := h.log.FreeSlot(inUse[r.Below(uint64(len(inUse)))], &h.out); err != nil {
						t.Fatalf("seed %d: %v", seed, err)
					}
					h.absorb()
				}
			case len(h.pending) > 0:
				var ready []int
				for i := range h.pending {
					if h.eligible(i) {
						ready = append(ready, i)
					}
				}
				h.step(ready[r.Below(uint64(len(ready)))])
			}
		}
		h.run()
		for _, ev := range h.eventsOf(disklog.Durable) {
			for _, e := range ev.Entries {
				if e.Kind == disklog.EntrySlot {
					slotWrites++
				}
			}
		}
		if err := trace.Check(h.sched.Trace(), diskLogRules(cfg.CommitDepth)...); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
	if seeds.Default() && slotWrites == 0 {
		t.Fatal("no seed wrote a slot")
	}
}

// [property] Random crashes with chunk slots written, freed and taken again for records keep every
// acknowledged round and slot and never keep the log from opening: each ends a cycle of rounds that
// open segments whose first block still holds a slot's chunk data, half of them as such a round's
// writes are done and no flush is, and tears the header block.
func TestRandomCrashesOverChunkSlotsOpen(t *testing.T) {
	t.Parallel()
	var overData, kept, dropped int
	data := [4][]byte{chunkData(0, 1), chunkData(1, 1), chunkData(2, 1), chunkData(3, 1)}
	seeds.Run(t, 1, 100, func(seed uint64) {
		r := core.NewRand(seed)
		cfg := testConfig(128)
		cfg.CommitDepth = int(r.Range(1, 3))
		h := slotHarness(t, core.BlocksPerChunk, 64, cfg)
		// acked is the version each slot in use holds by an acknowledged write.
		acked := map[core.LBA]uint64{}
		h.onEvent = func(ev disklog.Event) {
			if ev.Kind != disklog.Durable {
				return
			}
			for _, e := range ev.Entries {
				if e.Kind == disklog.EntrySlot {
					acked[h.geo.SlotLBA(e.Segment, e.Slot)] = e.Version
				}
			}
		}
		h.onWrite = func(a core.Action) {
			if h.log == nil || uint64(a.LBA)%core.BlocksPerChunk != 0 || isSlotWrite(a) {
				return
			}
			if b := h.read(a.LBA, 1); !isZeroBlock(b) {
				if _, err := disklog.DecodeSegmentHeader(b); err != nil {
					overData++
				}
			}
		}
		for cycle := range 8 {
			opened := overData
			for range r.Range(10, 80) {
				if overData > opened && r.Chance(1, 2) {
					for i := len(h.pending) - 1; i >= 0; i-- {
						if h.pending[i].act.Kind == core.ActDiskWrite {
							h.step(i)
						}
					}
					break
				}
				opened = overData
				switch inUse := h.log.SlotsInUse(nil); {
				case r.Chance(1, 30):
					h.run()
					h.checkpointRuns(nil, 0)
				case r.Chance(1, 4) && h.log.Queued()+h.log.InFlight() < 6 && len(inUse) < 8:
					v := r.Uint64()
					h.submit(disklog.Hot, h.whole(uint32(r.Below(16)), v, stamped(data[v%4], v)))
				case r.Chance(1, 3) && h.log.Queued()+h.log.InFlight() < 6:
					h.submit(disklog.Stream(r.Below(2)), h.write(uint32(r.Below(16)), uint16(r.Range(1, 120)), r.Uint64()))
				case r.Chance(1, 3) && len(inUse) > 0:
					lba := inUse[r.Below(uint64(len(inUse)))]
					if err := h.log.FreeSlot(lba, &h.out); err != nil {
						t.Fatalf("seed %d: %v", seed, err)
					}
					delete(acked, lba)
					h.absorb()
				case len(h.pending) > 0:
					var ready []int
					for i := range h.pending {
						if h.eligible(i) {
							ready = append(ready, i)
						}
					}
					h.step(ready[r.Below(uint64(len(ready)))])
				}
			}
			durable, inFlight := h.log.DurableLSN(), h.log.InFlight()
			h.crashRandom(r)
			res := h.recover(disklog.ModeOpen)
			switch {
			case res.err != nil || res.durable < durable:
				t.Fatalf("seed %d cycle %d: recovered to LSN %d, %v; LSN %d was acknowledged", seed, cycle, res.durable, res.err, durable)
			case res.durable > durable:
				kept++
			case inFlight > 0:
				dropped++
			}
			inUse := h.log.SlotsInUse(nil)
			for lba, v := range acked {
				if !slices.Contains(inUse, lba) || !bytes.Equal(h.read(lba, core.BlocksPerChunk), stamped(data[v%4], v)) {
					t.Fatalf("seed %d cycle %d: the acknowledged slot at LBA %d is in use %v, or its data is gone", seed, cycle, lba, slices.Contains(inUse, lba))
				}
			}
		}
	})
	if seeds.Default() && (overData == 0 || kept == 0 || dropped == 0) {
		t.Fatalf("seeds missed a case: %d segments opened over chunk data, %d crashes keeping a round in flight, %d dropping one", overData, kept, dropped)
	}
	t.Logf("%d segments opened over chunk data, %d crashes kept a round in flight, %d dropped one", overData, kept, dropped)
}

// stamped is data with version v in each of its last 64 blocks. Two chunks of the same data have the same
// second header block, and a power cut that lands one's can complete the header an earlier cut halved, a
// dropped round that recovery then takes for the log's (issue #245): this keeps that case out of the seeds.
func stamped(data []byte, v uint64) []byte {
	b := slices.Clone(data)
	for i := range 64 {
		binary.LittleEndian.PutUint64(b[len(b)-(i+1)*core.BlockSize:], v)
	}
	return b
}
