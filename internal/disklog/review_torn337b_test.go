package disklog_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// ownsRaft reports that a start replayed or called lost the Raft entries of shard owner.
func ownsRaft(res *recovered, owner uint32) bool {
	is := func(e disklog.Entry) bool { return e.Kind == disklog.EntryBlob && e.Owner == owner }
	return slices.ContainsFunc(res.replayed, func(ev disklog.Event) bool { return slices.ContainsFunc(ev.Entries, is) }) ||
		slices.ContainsFunc(res.lostRecords, func(l disklog.LostRecord) bool { return l.Entries == nil || slices.ContainsFunc(l.Entries, is) })
}

// keptByATornRound is a log of commit_depth 2 where LSN 3, a chunk write, and LSN 4 went out together and are acknowledged. The
// power went with LSN 5 and 6 in flight: nothing of LSN 5 landed, and the header of LSN 6, which names LSN 4 durable. Then a block
// of LSN 3's data rots.
func keptByATornRound(t *testing.T, four func(h *harness) disklog.Item) (h *harness, at4 core.LBA) {
	cfg := testConfig(0)
	cfg.CommitDepth = 2
	h = slotHarness(t, 1024, 8, cfg)
	for i := range uint32(2) {
		h.put(disklog.Hot, h.chunkWrite(i, 0, 1, uint64(i+1)))
	}
	write := func(n int) core.LBA {
		i := slices.IndexFunc(h.pending[n:], func(p pendingIO) bool { return p.act.Kind == core.ActDiskWrite })
		return h.pending[n+i].act.LBA
	}
	h.submit(disklog.Hot, h.chunkWrite(3, 0, 1, 3))
	at3 := write(0)
	n := len(h.pending)
	h.submit(disklog.Hot, four(h))
	at4 = write(n)
	h.run()
	if got := h.log.DurableLSN(); got != 4 {
		t.Fatalf("durable up to %d, want 4", got)
	}
	h.submit(disklog.Hot, h.chunkWrite(5, 0, 1, 5))
	n = len(h.pending)
	h.submit(disklog.Hot, h.chunkWrite(6, 0, 1, 6))
	at6 := write(n)
	h.stepWrites()
	h.disk.Crash(func(_ int, lba core.LBA) bool { return lba == at6 })
	h.disk.FlipBit(at3+1, 7, 1)
	return h, at4
}

// LSN 4 holds Raft entries. The first start keeps LSN 3, on the word of LSN 6's header, and replays LSN 4 to its shard; it
// erases LSN 6's header. A second start before the log writes a round must not forget LSN 4: it replays it, calls it lost or
// refuses the log.
func TestReviewRaftEntriesOneStartReplayedAreNotForgottenByTheNext(t *testing.T) {
	h, _ := keptByATornRound(t, func(h *harness) disklog.Item { return h.blob(disklog.BlobRaftEntries, 9, 600, 4) })
	for start := 1; start <= 2; start++ {
		res := h.recover(disklog.ModeOpen)
		if res.err == nil && !ownsRaft(res, 9) {
			t.Fatalf("start %d: replayed %v up to %d, lost %v, doubted %v; the acknowledged Raft entries of LSN 4 are gone without a word",
				start, res.lsns(), res.durable, lostLSNs(res), res.doubted)
		}
		h.crashLanding()
	}
}

// LSN 4 is a chunk write whose header rotted in its LSN. The first start calls it lost, so the disk's word proves no write absent.
// A second start before the log writes a round must say so too, or have the write in doubt.
func TestReviewAWriteOneStartCalledLostIsNotForgottenByTheNext(t *testing.T) {
	h, at4 := keptByATornRound(t, func(h *harness) disklog.Item { return h.chunkWrite(4, 0, 1, 4) })
	h.disk.FlipBit(at4, lsnByte+1, 0xa8)
	for start := 1; start <= 2; start++ {
		res := h.recover(disklog.ModeOpen)
		if res.err == nil && len(res.lostRecords) == 0 && !slices.ContainsFunc(res.doubted, func(e disklog.Entry) bool { return e.Chunk == chunkOf(4) }) {
			t.Fatalf("start %d: replayed %v up to %d, lost none, doubted %v; the acknowledged write of LSN 4 is gone without a word",
				start, res.lsns(), res.durable, res.doubted)
		}
		h.crashLanding()
	}
}

// commit_depth 2. A block of LSN 2's Raft entries rots, and the header of LSN 3 rots past its first sector, which reads as a torn
// one. LSN 4, Raft entries of another shard that went out with LSN 3, is whole and acknowledged. LSN 4 proves LSN 2 lost and says
// nothing of LSN 3. A start must not open and leave out LSN 4 with no word of it.
func TestReviewAWholeRaftRoundIsNotCutOffBehindALostOne(t *testing.T) {
	cfg := testConfig(0)
	cfg.CommitDepth = 2
	h := slotHarness(t, 1024, 8, cfg)
	h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
	h.put(disklog.Hot, h.blob(disklog.BlobRaftEntries, 7, 600, 2))
	two := h.lastHeader()
	h.submit(disklog.Hot, h.chunkWrite(3, 0, 200, 3))
	three := h.pending[slices.IndexFunc(h.pending, func(p pendingIO) bool { return p.act.Kind == core.ActDiskWrite })].act.LBA
	h.submit(disklog.Hot, h.blob(disklog.BlobRaftEntries, 9, 600, 4))
	h.run()
	if got := h.log.DurableLSN(); got != 4 {
		t.Fatalf("durable up to %d, want 4", got)
	}
	h.crashLanding()
	h.disk.FlipBit(two+1, 7, 1)
	h.disk.FlipBit(three, 600, 1)
	if res := h.recover(disklog.ModeOpen); res.err == nil && !ownsRaft(res, 9) {
		t.Fatalf("replayed %v up to %d, lost %v, doubted %v; the acknowledged Raft entries of LSN 4 are gone without a word", res.lsns(), res.durable, lostLSNs(res), res.doubted)
	}
}

// The disk of TestAnAcknowledgedWriteBehindARottedRaftRoundStaysInDoubtOverACut, whose start marks LSN 5's header, flushes, erases
// LSN 4's and flushes. Any one of those I/Os fails: the start is refused with the rule and the block, and with any of what it had
// written landing, or all, the next start opens and has LSN 5's write in doubt.
func TestReviewAFailedMarkFlushOrErasureKeepsTheDoubt(t *testing.T) {
	failed := 0
	for nth := 1; ; nth++ {
		hit := false
		for sub := range 8 {
			cfg := testConfig(0)
			cfg.CommitDepth = 2
			h := slotHarness(t, 1024, 8, cfg)
			for i := range uint32(3) {
				h.put(disklog.Hot, h.chunkWrite(i, 0, 1, uint64(i+1)))
			}
			h.submit(disklog.Hot, h.blob(disklog.BlobRaftEntries, 9, 600, 4))
			four := h.pending[slices.IndexFunc(h.pending, func(p pendingIO) bool { return p.act.Kind == core.ActDiskWrite })].act.LBA
			h.submit(disklog.Hot, h.chunkWrite(9, 0, 1, 9))
			h.run()
			h.crashLanding()
			h.disk.FlipBit(four+1, 7, 1)
			n, flushed := 0, false
			h.failWhen = func(a core.Action) core.DiskError {
				if a.Settle || a.Kind != core.ActDiskWrite && a.Kind != core.ActDiskFsync {
					return core.DiskOK
				}
				n++
				if a.Kind == core.ActDiskWrite && a.LBA == four && !flushed {
					t.Fatalf("LSN 4's header is erased before a flush")
				}
				flushed = flushed || a.Kind == core.ActDiskFsync
				if n == nth {
					hit = true
					return core.DiskIO
				}
				return core.DiskOK
			}
			res := h.recover(disklog.ModeOpen)
			h.failWhen = nil
			if hit {
				failed++
				var ue *disklog.UnreadError
				if !errors.As(res.err, &ue) || ue.Rule != disklog.RuleErase {
					t.Fatalf("I/O %d failed: %v, want the start refused by rule %q", nth, res.err, disklog.RuleErase)
				}
			}
			h.disk.Crash(func(i int, _ core.LBA) bool { return sub>>i&1 != 0 })
			res = h.recover(disklog.ModeOpen)
			if res.err != nil || !slices.ContainsFunc(res.doubted, func(e disklog.Entry) bool { return e.Chunk == chunkOf(9) }) {
				t.Fatalf("I/O %d failed, landing %b: %v, replayed %v, doubted %v", nth, sub, res.err, res.lsns(), res.doubted)
			}
		}
		if !hit {
			break
		}
	}
	if failed != 4*8 {
		t.Fatalf("%d failures played, want a mark, a flush, an erasure and a flush, 8 landings each", failed)
	}
}
