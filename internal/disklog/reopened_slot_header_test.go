package disklog_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
)

// slotSegmentOpenedAgain is a disk whose segment 2 held a chunk slot, by the manifest if listed, else by a record after it, was freed, and was
// opened again for a round of each of items, all acknowledged.
func slotSegmentOpenedAgain(t *testing.T, listed bool, items func(h *harness) []disklog.Item) (*harness, []disklog.Entry) {
	h := slotHarness(t, 4096, 8, testConfig(0))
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
	var ents []disklog.Entry
	for _, it := range items(h) {
		h.submit(disklog.Cold, it)
		h.run()
		d := h.eventsOf(disklog.Durable)
		if last := d[len(d)-1]; last.Segment != 2 {
			t.Fatalf("the round went to segment %d, want 2, which held the slot", last.Segment)
		}
		ents = append(ents, d[len(d)-1].Entries...)
	}
	h.crashLanding()
	return h, ents
}

func oneWrite(h *harness) []disklog.Item { return []disklog.Item{h.write(7, 1, 7)} }

// The segment's first block, its header, goes bad under the last acknowledged round: the disk opens, and keeps the write or says that it is in
// doubt, at that start and at each one after it, until a checkpoint holds the doubt.
func TestAWriteUnderADamagedHeaderOfAReopenedSlotSegmentIsKeptOrInDoubt(t *testing.T) {
	type damage struct {
		name   string
		do     func(h *harness, head core.LBA)
		mended bool // the block reads well again after the first start
		kept   bool
	}
	for _, listed := range []bool{true, false} {
		for _, tc := range []damage{
			{name: "its reads fail", do: func(h *harness, head core.LBA) { h.failTimes(head, -1) }},
			{name: "its reads fail during one start", do: func(h *harness, head core.LBA) { h.failTimes(head, -1) }, mended: true},
			{name: "one read fails", do: func(h *harness, head core.LBA) { h.failTimes(head, 1) }, kept: true},
			{name: "both copies fail their checksum", do: func(h *harness, head core.LBA) { disklogtest.RotHeader(h.disk, head, 20, 0x10) }},
			{name: "its first sector is what lay there before", do: func(h *harness, head core.LBA) {
				h.disk.Put(head, slices.Concat(chunkData(2, 1)[:512], h.disk.Read(head, 1)[512:]))
			}, kept: true},
		} {
			h, ents := slotSegmentOpenedAgain(t, listed, oneWrite)
			acked := h.acked()
			tc.do(h, h.geo.LBA(2, 0))
			for start := range 3 {
				res := h.reopen()
				switch kept := res.durable >= acked && len(res.doubted) == 0; {
				case tc.kept && !kept, !kept && !slices.Equal(res.doubted, ents):
					t.Fatalf("listed %v, %s, start %d: opened at LSN %d of %d, %+v in doubt; want %+v kept or in doubt", listed, tc.name, start, res.durable, acked, res.doubted, ents)
				}
				if tc.mended {
					h.failWhen = nil
				}
				if start == 1 {
					for i := range uint32(8) {
						h.submit(disklog.Hot, h.whole(10+i, 1, chunkData(10+i, 1)))
						h.submit(disklog.Cold, h.write(20+i, 1, uint64(20+i)))
					}
					h.run()
					if !tc.kept {
						acked = h.acked() + 1
					}
				}
				h.crashLanding()
			}
		}
	}
}

// What the round holds besides writes, such as Raft entries, nobody could be told is in doubt, so the disk refuses, as it does with two
// rounds in the segment, the later naming the earlier durable.
func TestARoundNoDoubtCoversUnderADamagedHeaderOfAReopenedSlotSegmentRefusesTheDisk(t *testing.T) {
	for name, items := range map[string]func(h *harness) []disklog.Item{
		"raft entries": func(h *harness) []disklog.Item { return []disklog.Item{h.blob(disklog.BlobRaftEntries, 3, 100, 9)} },
		"two rounds":   func(h *harness) []disklog.Item { return []disklog.Item{h.write(7, 1, 7), h.write(8, 1, 8)} },
	} {
		for _, listed := range []bool{true, false} {
			h, _ := slotSegmentOpenedAgain(t, listed, items)
			h.failTimes(h.geo.LBA(2, 0), -1)
			var ce *disklog.CorruptError
			if res := h.recover(disklog.ModeOpen); !errors.As(res.err, &ce) {
				t.Errorf("%s, listed %v: %v; want the log called corrupt", name, listed, res)
			}
		}
	}
}

// A segment that holds slots and no record opens with its first block unreadable, and nothing is in doubt: a read of the slot finds it.
func TestAnUnreadableFirstBlockOfASlotSegmentInUseCostsNothing(t *testing.T) {
	for _, listed := range []bool{true, false} {
		h := slotHarness(t, 4096, 8, testConfig(0))
		h.put(disklog.Hot, h.write(1, 1, 1))
		h.put(disklog.Hot, h.whole(2, 1, chunkData(2, 1)))
		if listed {
			h.checkpointRuns(nil, 0)
			h.nameManifest()
		}
		h.put(disklog.Hot, h.write(3, 1, 3))
		acked := h.acked()
		h.crashLanding()
		h.failTimes(h.geo.LBA(2, 0), -1)
		if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable != acked || len(res.doubted) != 0 || len(res.slotHeads) != 0 {
			t.Errorf("listed %v: %v; want LSN %d and nothing in doubt", listed, res, acked)
		}
	}
}
