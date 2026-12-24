package disklog_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// Regression (#337): the last acknowledged record's header rots, and a power cut lands the header of the round in flight
// behind it and not that round's data, in the log or in a chunk slot. That header names the rotted record durable, which is
// lost; nothing vouches for the round itself, so it is dropped with its write in doubt, never replayed as one the disk holds.
// Every later start says the same, also one that reads the rotted header whole again.
func TestATornRoundBehindALostRecordIsNotReplayed(t *testing.T) {
	for _, slot := range []bool{false, true} {
		for _, heals := range []bool{false, true} {
			t.Run(fmt.Sprintf("slot %v, header reads whole again %v", slot, heals), func(t *testing.T) {
				h := slotHarness(t, 4096, 8, testConfig(0))
				h.twoBlockWrites(4)
				evs := h.eventsOf(disklog.Durable)
				last := evs[len(evs)-1].LBA
				torn := h.write(9, 2, 9)
				if slot {
					torn = h.whole(9, 9, chunkData(9, 9))
				}
				h.submit(disklog.Hot, torn)
				var data []core.LBA
				for _, p := range h.pending {
					if p.act.Kind == core.ActDiskWrite && slot && p.act.Len == core.ChunkSize {
						data = append(data, p.act.LBA, p.act.LBA+core.BlocksPerChunk)
					} else if p.act.Kind == core.ActDiskWrite && !slot {
						data = append(data, p.act.LBA+1, p.act.LBA+3)
					}
				}
				if len(data) != 2 {
					t.Fatalf("the round's data lies at %v, want one write", data)
				}
				h.stepWrites()
				h.disk.Crash(func(_ int, lba core.LBA) bool { return lba < data[0] || lba >= data[1] })
				h.disk.Flush()
				sound := h.read(last, 1)
				rotHeader(h, last)
				for start := range 3 {
					res := h.reopen()
					held := slices.ContainsFunc(res.replayed, func(ev disklog.Event) bool {
						return slices.ContainsFunc(ev.Entries, func(e disklog.Entry) bool { return e.Chunk == chunkOf(9) })
					})
					if held || !slices.ContainsFunc(res.doubted, func(e disklog.Entry) bool { return e.Chunk == chunkOf(9) && e.Version == 9 }) {
						t.Fatalf("start %d replayed %v (the torn round %v), durable %d, lost %v, %d in doubt; want the round whose data never landed dropped in doubt",
							start, res.lsns(), held, res.durable, lostLSNs(res), len(res.doubted))
					}
					if start == 0 && (res.durable != 4 || !slices.Equal(lostLSNs(res), []uint64{4}) || len(res.doubted) != 1) {
						t.Fatalf("durable %d, lost %v, %d in doubt; want LSN 4 lost and the round's one write in doubt", res.durable, lostLSNs(res), len(res.doubted))
					}
					h.put(disklog.Hot, h.write(uint32(20+start), 1, uint64(20+start)))
					if heals && start == 0 {
						h.disk.Put(last, sound)
					}
					h.crashLanding()
				}
			})
		}
	}
}

// The same with the round's data landed: it is kept, as its disk may have acknowledged it.
func TestAWholeRoundBehindALostRecordIsReplayed(t *testing.T) {
	for _, slot := range []bool{false, true} {
		h := slotHarness(t, 4096, 8, testConfig(0))
		h.twoBlockWrites(4)
		evs := h.eventsOf(disklog.Durable)
		last := evs[len(evs)-1].LBA
		next := h.write(9, 2, 9)
		if slot {
			next = h.whole(9, 9, chunkData(9, 9))
		}
		h.submit(disklog.Hot, next)
		h.stepWrites()
		h.disk.Crash(func(int, core.LBA) bool { return true })
		rotHeader(h, last)
		res := h.recover(disklog.ModeOpen)
		if res.err != nil || res.durable != 5 || !slices.Equal(lostLSNs(res), []uint64{4}) || !slices.Contains(res.lsns(), 5) || len(res.doubted) != 0 {
			t.Fatalf("slot %v: %v, durable %d, lost %v, replayed %v, %d in doubt; want LSN 4 alone lost", slot, res.err, res.durable, lostLSNs(res), res.lsns(), len(res.doubted))
		}
	}
}
