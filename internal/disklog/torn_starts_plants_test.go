package disklog_test

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// tornBehindLost is a disk whose last acknowledged record, LSN 4, a Raft round alone, rotted in its data, and whose power went with the
// header of the round behind it on disk and not that round's data. A power cut ends the first start at its cut-th write or
// flush, what it wrote before landed, or none for 0; it returns the start after, which nothing was written before.
func tornBehindLost(t *testing.T, cut int, plant func(*disklog.Recovery)) *recovered {
	h := slotHarness(t, 4096, 8, testConfig(0))
	h.twoBlockWrites(3)
	h.put(disklog.Hot, h.blob(disklog.BlobRaftEntries, userBlobOwner, 600, 1))
	evs := h.eventsOf(disklog.Durable)
	last := evs[len(evs)-1].LBA
	h.submit(disklog.Hot, h.write(9, 2, 9))
	i := slices.IndexFunc(h.pending, func(p pendingIO) bool { return p.act.Kind == core.ActDiskWrite })
	data := h.pending[i].act.LBA + 1
	h.stepWrites()
	h.disk.Crash(func(_ int, lba core.LBA) bool { return lba < data })
	h.disk.Flush()
	h.disk.FlipBit(last+1, 7, 1)
	h.plant = plant
	n := 0
	h.recoverOnce(disklog.ModeOpen, func(a core.Action) bool {
		if a.Settle || a.Kind != core.ActDiskWrite && a.Kind != core.ActDiskFsync {
			return false
		}
		if n++; n != cut {
			return false
		}
		h.disk.Crash(func(int, core.LBA) bool { return true })
		return true
	})
	return h.recover(disklog.ModeOpen)
}

func (r *recovered) replays(c core.ChunkID) bool {
	return slices.ContainsFunc(r.replayed, func(ev disklog.Event) bool {
		return slices.ContainsFunc(ev.Entries, func(e disklog.Entry) bool { return e.Chunk == c })
	})
}

// A start that never asks a round behind a lost record whether its data landed replays a write the disk does not hold; one
// that takes no doubt mark's word that the log's last record is lost refuses a log that an earlier start was cut in.
func TestPlantedBugsBreakAStartPastATornRoundBehindALostRecord(t *testing.T) {
	trusted, refused := 0, 0
	for cut := range 6 {
		res := tornBehindLost(t, cut, nil)
		if res.err != nil || res.replays(chunkOf(9)) || !slices.Equal(lostLSNs(res), []uint64{4}) {
			t.Fatalf("cut %d: the next start replayed the torn round %v, lost %v, %v: want LSN 4 lost and the round dropped", cut, res.replays(chunkOf(9)), lostLSNs(res), res.err)
		}
		if tornBehindLost(t, cut, disklog.TrustTorn).replays(chunkOf(9)) {
			trusted++
		}
		if tornBehindLost(t, cut, disklog.DeafToMarks).err != nil {
			refused++
		}
	}
	if trusted == 0 {
		t.Error("with torn rounds trusted, no start replayed the round whose data never landed")
	}
	if refused == 0 {
		t.Error("deaf to the mark at the log's end, no start refused the log")
	}
}
