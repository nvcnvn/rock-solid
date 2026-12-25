package disklog_test

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// The header of LSN 3, acknowledged, rots. Behind it two rounds are in flight when the power goes: LSN 4, a Raft round or
// a write whose header spans two sectors, lands its header, or half of it, and not the rest, and LSN 5 lands whole. Only
// LSN 3 is lost: nothing says LSN 4 ever finished, so the log ends before it, as it does behind a sound LSN 3.
func TestATornRoundBehindALostRecordIsNotLostToo(t *testing.T) {
	for _, rot := range []bool{false, true} {
		for _, wide := range []bool{false, true} {
			t.Run(fmt.Sprintf("LSN 3 rotted %v, half a header %v", rot, wide), func(t *testing.T) {
				cfg := testConfig(0)
				cfg.CommitDepth = 2
				h := slotHarness(t, 1024, 8, cfg)
				for i := range uint32(3) {
					h.put(disklog.Hot, h.chunkWrite(i, 0, 1, uint64(i+1)))
				}
				last := h.lastHeader()
				four := h.blob(disklog.BlobRaftEntries, 9, 600, 4)
				if wide {
					four = h.chunkWrite(8, 0, 200, 8)
				}
				h.submit(disklog.Hot, four)
				at := h.pending[slices.IndexFunc(h.pending, func(p pendingIO) bool { return p.act.Kind == core.ActDiskWrite })].act.LBA
				h.submit(disklog.Hot, h.chunkWrite(9, 0, 1, 9))
				h.stepWrites()
				h.disk.CrashSectors(func(_ int, lba core.LBA, s int) bool {
					return !(wide && lba == at && s > 0) && (wide || lba != at+1)
				})
				var lost []uint64
				if rot {
					rotHeader(h, last)
					lost = []uint64{3}
				}
				for start := 1; start <= 3; start++ {
					res := h.recover(disklog.ModeOpen)
					if res.err != nil || res.durable != 3 || !slices.Equal(lostLSNs(res), lost) {
						t.Fatalf("start %d: %v, replayed %v up to %d, lost %v; want the log to end at LSN 3 and %v lost", start, res.err, res.lsns(), res.durable, lostLSNs(res), lost)
					}
					h.crashLanding()
				}
			})
		}
	}
}

// At commit_depth 2, a block of LSN 3, a Raft round, rots, and LSN 4's header, or a block of its Raft entries, fails its
// read; LSN 5 lies whole past both, and all were acknowledged. LSN 5 proves LSN 3 lost and not LSN 4. The loss of a Raft
// round leaves the disk's word on its chunks standing, so the start may not end the log before LSN 4 without a word.
func TestAnUnreadableRecordBehindALostRaftRoundFailsTheStart(t *testing.T) {
	for _, header := range []bool{true, false} {
		cfg := testConfig(0)
		cfg.CommitDepth = 2
		h := slotHarness(t, 1024, 8, cfg)
		for i := range uint32(2) {
			h.put(disklog.Hot, h.chunkWrite(i, 0, 1, uint64(i+1)))
		}
		h.put(disklog.Hot, h.blob(disklog.BlobRaftEntries, 9, 600, 4))
		three := h.lastHeader()
		four, bad := h.chunkWrite(8, 0, 1, 8), core.LBA(0)
		if !header {
			four, bad = h.blob(disklog.BlobRaftEntries, 9, 600, 5), 1
		}
		h.submit(disklog.Hot, four)
		at := h.pending[slices.IndexFunc(h.pending, func(p pendingIO) bool { return p.act.Kind == core.ActDiskWrite })].act.LBA
		h.submit(disklog.Hot, h.chunkWrite(9, 0, 1, 9))
		h.run()
		if got := h.log.DurableLSN(); got != 5 {
			t.Fatalf("durable up to %d, want both rounds acknowledged", got)
		}
		h.crashLanding()
		h.disk.FlipBit(three+1, 7, 1)
		h.disk.StickyBad(at+bad, at+bad, sim.FailIO)
		var unread *disklog.UnreadError
		if res := h.recover(disklog.ModeOpen); !errors.As(res.err, &unread) || unread.LBA != at {
			t.Fatalf("header unread %v: %v, replayed %v up to %d, lost %v, doubted %v; want the start refused over block %d", header, res.err, res.lsns(), res.durable, lostLSNs(res), res.doubted, at)
		}
	}
}

// A block of LSN 3, a Raft round, rots, and the header of LSN 5, the last write acknowledged, fails its read. LSN 4 proves
// LSN 3 lost, which says nothing of LSN 5: the start is refused, as it is with a sound LSN 3.
func TestAnUnreadableLastHeaderBehindALostRaftRoundFailsTheStart(t *testing.T) {
	h := slotHarness(t, 1024, 8, testConfig(0))
	for i := range uint32(2) {
		h.put(disklog.Hot, h.chunkWrite(i, 0, 1, uint64(i+1)))
	}
	h.put(disklog.Hot, h.blob(disklog.BlobRaftEntries, 9, 600, 4))
	three := h.lastHeader()
	h.put(disklog.Hot, h.chunkWrite(8, 0, 1, 8))
	h.put(disklog.Hot, h.chunkWrite(9, 0, 1, 9))
	five := h.lastHeader()
	h.crashLanding()
	h.disk.FlipBit(three+1, 7, 1)
	h.disk.StickyBad(five, five, sim.FailIO)
	var unread *disklog.UnreadError
	if res := h.recover(disklog.ModeOpen); !errors.As(res.err, &unread) || unread.LBA != five {
		t.Fatalf("%v, replayed %v up to %d, lost %v, doubted %v; want the start refused over block %d", res.err, res.lsns(), res.durable, lostLSNs(res), res.doubted, five)
	}
}
