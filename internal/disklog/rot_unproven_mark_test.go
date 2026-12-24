package disklog_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// The header of the last acknowledged record fails its read, or rots past its first sector, and a power cut lands the
// header of the round in flight behind it and not its data. A start reports the record lost and drops the round, whose
// header, marked in doubt, proves the loss, as does the dead header written over the lost record. A cut before the start's
// flush can land the mark alone: the next start says the same, on the mark's word, and does not refuse the disk.
func TestALossOnlyAMarkProvesOpensAgainBeforeTheNextRound(t *testing.T) {
	for _, unread := range []bool{true, false} {
		for _, landing := range []string{"no cut", "mark and dead header", "mark alone", "dead header alone", "neither"} {
			t.Run(fmt.Sprintf("header unread %v, %s", unread, landing), func(t *testing.T) {
				h := slotHarness(t, 1024, 8, testConfig(0))
				for i := range uint32(3) {
					h.put(disklog.Hot, h.chunkWrite(i, 0, 200, uint64(i+1)))
				}
				last := h.lastHeader()
				h.submit(disklog.Hot, h.chunkWrite(9, 0, 1, 9))
				at := h.pending[slices.IndexFunc(h.pending, func(p pendingIO) bool { return p.act.Kind == core.ActDiskWrite })].act.LBA
				h.stepWrites()
				h.disk.Crash(func(_ int, lba core.LBA) bool { return lba == at })
				if unread {
					h.disk.StickyBad(last, last, sim.FailIO)
				} else {
					disklogtest.RotHeader(h.disk, last, 600, 1)
				}
				if landing != "no cut" {
					h.cutBeforeFlush(func(lba core.LBA) bool {
						return landing == "mark and dead header" || landing == "mark alone" && lba == at || landing == "dead header alone" && lba == last
					})
					if unread && (landing == "mark alone" || landing == "neither") {
						h.disk.StickyBad(last, last, sim.FailIO)
					}
				}
				for start := 1; start <= 3; start++ {
					res := h.recover(disklog.ModeOpen)
					if res.err != nil || res.durable != 3 || !slices.Equal(lostLSNs(res), []uint64{3}) || !slices.Equal(res.lsns(), []uint64{1, 2}) {
						t.Fatalf("start %d: %v, replayed %v up to %d, lost %v; want LSNs 1 and 2, and 3 lost", start, res.err, res.lsns(), res.durable, lostLSNs(res))
					}
					if len(res.doubted) != 1 || res.doubted[0].Chunk != chunkOf(9) {
						t.Fatalf("start %d: %v in doubt, want the torn round's one write", start, res.doubted)
					}
					h.crashLanding()
				}
			})
		}
	}
}

// The same behind a lost record of Raft entries alone: recovery leaves its header, which says whose rounds are lost, so
// no dead header proves the loss, and the mark alone does at every start until the log writes a round.
func TestALostRaftRoundOnlyAMarkProvesOpensAtEveryStart(t *testing.T) {
	h := slotHarness(t, 1024, 8, testConfig(0))
	for i := range uint32(2) {
		h.put(disklog.Hot, h.chunkWrite(i, 0, 1, uint64(i+1)))
	}
	h.put(disklog.Hot, h.blob(disklog.BlobRaftEntries, 9, 600, 4))
	last := h.lastHeader()
	h.submit(disklog.Hot, h.chunkWrite(9, 0, 1, 9))
	at := h.pending[slices.IndexFunc(h.pending, func(p pendingIO) bool { return p.act.Kind == core.ActDiskWrite })].act.LBA
	h.stepWrites()
	h.disk.Crash(func(_ int, lba core.LBA) bool { return lba == at })
	h.disk.FlipBit(last+1, 7, 1)
	for start := 1; start <= 3; start++ {
		res := h.recover(disklog.ModeOpen)
		if res.err != nil || res.durable != 3 || !slices.Equal(lostLSNs(res), []uint64{3}) || len(res.doubted) != 1 {
			t.Fatalf("start %d: %v, replayed %v up to %d, lost %v, doubted %v; want the Raft round of LSN 3 lost and the torn write in doubt",
				start, res.err, res.lsns(), res.durable, lostLSNs(res), res.doubted)
		}
		h.crashLanding()
	}
}

// LSN 2's header fails its read and a block of LSN 3's data rots; both were acknowledged, nothing was in flight and no
// power cut tore a write. Every start opens the disk, reports LSN 2 lost and holds LSN 3's write or has it in doubt.
func TestARottedLastWriteBehindALostRecordOpensAtEveryStart(t *testing.T) {
	h := slotHarness(t, 1024, 8, testConfig(0))
	for i := range uint32(2) {
		h.put(disklog.Hot, h.chunkWrite(i, 0, 1, uint64(i+1)))
	}
	two := h.lastHeader()
	h.put(disklog.Hot, h.chunkWrite(2, 0, 1, 3))
	h.disk.FlipBit(h.lastHeader()+1, 7, 1)
	h.crashLanding()
	h.disk.StickyBad(two, two, sim.FailIO)
	for start := 1; start <= 3; start++ {
		res := h.recover(disklog.ModeOpen)
		if res.err != nil || !slices.Equal(lostLSNs(res), []uint64{2}) || !slices.Contains(res.lsns(), 3) && len(res.doubted) != 1 {
			t.Fatalf("start %d: %v, replayed %v, lost %v, doubted %v", start, res.err, res.lsns(), lostLSNs(res), res.doubted)
		}
		h.crashLanding()
	}
}

// cutBeforeFlush runs a start that loses its power at its first flush after a write, the blocks land picks landing.
func (h *harness) cutBeforeFlush(land func(core.LBA) bool) {
	h.t.Helper()
	wrote := false
	if _, crashed := h.recoverOnce(disklog.ModeOpen, func(a core.Action) bool {
		if wrote && a.Kind == core.ActDiskFsync {
			h.disk.Crash(func(_ int, lba core.LBA) bool { return land(lba) })
			return true
		}
		wrote = wrote || a.Kind == core.ActDiskWrite
		return false
	}); !crashed {
		h.t.Fatal("the start wrote nothing")
	}
}
