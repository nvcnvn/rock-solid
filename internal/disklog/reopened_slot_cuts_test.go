package disklog_test

import (
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// The chunk in the slot holds its segment's index at byte 40 and zeros behind byte 52; a power cut lands the record
// of the round that opens the segment again, and not its header.
func TestAPowerCutOverChunkDataThatHoldsTheSegmentsIndexOpensClean(t *testing.T) {
	for _, listed := range []bool{true, false} {
		for name, item := range map[string]func(h *harness) disklog.Item{
			"a write":      func(h *harness) disklog.Item { return h.write(7, 1, 7) },
			"raft entries": func(h *harness) disklog.Item { return h.blob(disklog.BlobRaftEntries, 3, 100, 9) },
		} {
			h := slotHarness(t, 4096, 8, testConfig(0))
			h.put(disklog.Hot, h.write(1, 1, 1))
			data := chunkData(2, 1)
			clear(data[:core.BlockSize])
			binary.LittleEndian.PutUint32(data[40:], 2)
			h.put(disklog.Hot, h.whole(2, 1, data))
			if in := h.log.SlotsInUse(nil); len(in) != 1 || in[0] != h.geo.SlotLBA(2, 0) {
				t.Fatalf("slots %v", in)
			}
			if listed {
				h.checkpointRuns(nil, 0)
				h.nameManifest()
			}
			if err := h.log.FreeSlot(h.geo.SlotLBA(2, 0), &h.out); err != nil {
				t.Fatal(err)
			}
			h.absorb()
			h.holdTrims = true
			h.put(disklog.Hot, h.write(3, 1, 3))
			h.holdTrims = false
			h.run() // The TRIM ends, and no flush follows it.
			acked := h.acked()
			h.submit(disklog.Cold, item(h))
			if h.pending[0].act.LBA != h.geo.LBA(2, 0) {
				t.Fatalf("pending %+v", h.pending)
			}
			h.step(0)
			h.crashLanding(h.geo.LBA(2, 1), h.geo.LBA(2, 2))
			if !slices.Equal(h.read(h.geo.LBA(2, 0), 1), data[:core.BlockSize]) {
				t.Fatal("the cut did not take the TRIM's zeros back")
			}
			res := h.recover(disklog.ModeOpen)
			if res.err != nil || res.durable != acked || len(res.doubted) != 0 {
				t.Errorf("listed %v, %s: %v, %d in doubt; want LSN %d and no doubt", listed, name, res, len(res.doubted), acked)
			}
		}
	}
}

// roundsInAReopenedSlotSegment is slotSegmentOpenedAgain with the rounds of cold and hot in flight together, all acknowledged.
func roundsInAReopenedSlotSegment(t *testing.T, listed bool, cold, hot func(h *harness) disklog.Item) (*harness, []disklog.Entry) {
	cfg := testConfig(1024)
	cfg.CommitDepth = 2
	h := slotHarness(t, 4096, 8, cfg)
	h.put(disklog.Hot, h.write(1, 1, 1))
	h.put(disklog.Hot, h.whole(2, 1, chunkData(2, 1)))
	if listed {
		h.checkpointRuns(nil, 0)
		h.nameManifest()
	}
	if err := h.log.FreeSlot(h.geo.SlotLBA(2, 0), &h.out); err != nil {
		t.Fatal(err)
	}
	h.absorb()
	h.put(disklog.Hot, h.write(3, 1, 3))
	n := len(h.eventsOf(disklog.Durable))
	h.submit(disklog.Cold, cold(h))
	if hot != nil {
		h.submit(disklog.Hot, hot(h))
	}
	h.run()
	var ents []disklog.Entry
	d := h.eventsOf(disklog.Durable)[n:]
	if d[0].Segment != 2 || d[0].Block != 1 {
		t.Fatalf("the round went to segment %d block %d", d[0].Segment, d[0].Block)
	}
	for _, e := range d {
		ents = append(ents, e.Entries...)
	}
	h.crashLanding()
	return h, ents
}

// Every power cut in the start that puts the writes in doubt, the block bad then or not at the next start: kept, in doubt or refused, always.
func TestTheDoubtOutlivesEveryCutOfTheStart(t *testing.T) {
	t.Parallel()
	for _, listed := range []bool{true, false} {
		for _, long := range []bool{false, true} {
			for _, two := range []bool{false, true} {
				if listed && !(long && two) {
					continue // Most of the time of this test.
				}
				for _, mended := range []bool{false, true} {
					cold := func(h *harness) disklog.Item { return h.write(7, 1, 7) }
					if long {
						cold = func(h *harness) disklog.Item { return h.write(7, 1010, 7) }
					}
					var hot func(h *harness) disklog.Item
					if two {
						hot = func(h *harness) disklog.Item { return h.write(8, 1, 8) }
					}
					h, ents := roundsInAReopenedSlotSegment(t, listed, cold, hot)
					name := fmt.Sprintf("listed %v long %v two %v mended %v", listed, long, two, mended)
					head := h.geo.LBA(2, 0)
					im := h.image(nil)
					cuts, doubts, keeps, refusals := 0, 0, 0, 0
					h.walkCuts(im, func() { h.failWhen = nil; h.failTimes(head, -1) }, func(_ *recovered, how string) {
						cuts++
						if mended {
							h.failWhen = nil
						}
						for start := range 2 {
							res := h.recover(disklog.ModeOpen)
							if res.err != nil {
								refusals++
								h.crashLanding()
								continue
							}
							for _, e := range ents {
								kept := slices.ContainsFunc(res.replayed, func(ev disklog.Event) bool { return slices.Contains(ev.Entries, e) })
								switch {
								case slices.Contains(res.doubted, e):
									doubts++
								case kept:
									keeps++
								default:
									t.Errorf("%s, the start %s, start %d: %+v neither kept nor in doubt: %v", name, how, start, e, res)
								}
							}
							h.crashLanding()
						}
					})
					if refusals > 0 {
						t.Errorf("%s: %d starts refused the disk, whose writes a doubt covers", name, refusals)
					}
					t.Logf("%s: %d cuts, %d in doubt, %d kept, %d refused", name, cuts, doubts, keeps, refusals)
				}
			}
		}
	}
}

// A round of Raft entries in flight together with the one under the damaged header, acknowledged as it is: refused, not dropped.
func TestARaftRoundBehindTheOneInDoubtRefuses(t *testing.T) {
	for _, listed := range []bool{true, false} {
		h, _ := roundsInAReopenedSlotSegment(t, listed, func(h *harness) disklog.Item { return h.write(7, 1, 7) },
			func(h *harness) disklog.Item { return h.blob(disklog.BlobRaftEntries, 3, 100, 9) })
		h.failTimes(h.geo.LBA(2, 0), -1)
		var ce *disklog.CorruptError
		if res := h.recover(disklog.ModeOpen); !errors.As(res.err, &ce) {
			t.Errorf("listed %v: %v; want the log called corrupt", listed, res)
		}
	}
}

// What is written right after the start that put the write in doubt, before any checkpoint holds the doubt, takes no segment its mark lies in.
func TestTheDoubtOutlivesTheWritesAfterTheStart(t *testing.T) {
	for _, listed := range []bool{true, false} {
		h, ents := slotSegmentOpenedAgain(t, listed, oneWrite)
		h.failTimes(h.geo.LBA(2, 0), -1)
		if res := h.reopen(); !slices.Equal(res.doubted, ents) {
			t.Fatalf("listed %v: %+v in doubt", listed, res.doubted)
		}
		for i := range uint32(8) {
			if h.slotReady(core.NoBuf) {
				h.submit(disklog.Hot, h.whole(10+i, 1, chunkData(10+i, 1)))
			}
			h.submit(disklog.Cold, h.write(20+i, 1, uint64(20+i)))
			h.run()
		}
		h.crashLanding()
		if res := h.reopen(); !slices.Equal(res.doubted, ents) {
			t.Errorf("listed %v: %+v in doubt at the next start, want %+v", listed, res.doubted, ents)
		}
	}
}
