package disklog_test

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// writeUnflushed submits it to stream s and completes its record's writes, unflushed, returning where they went.
func (h *harness) writeUnflushed(s disklog.Stream, it disklog.Item) []core.LBA {
	h.t.Helper()
	var writes []core.LBA
	h.submit(s, it)
	for i := len(h.pending) - 1; i >= 0; i-- {
		if a := h.pending[i].act; a.Kind == core.ActDiskWrite {
			writes = append(writes, a.LBA)
			h.step(i)
		}
	}
	return writes
}

// At commit_depth 2 rounds 2 and 3 are acknowledged together, so round 3's header names only round 1 durable. Rounds 4
// and 5 are in flight when the power goes, and only 5's record lands. Round 2's header turns bad past its first sector,
// which reads as torn: round 5, two past it, is all that proves it was durable. Every start opens at round 3 and
// reports round 2 lost, with the same writes in doubt: the first leaves that proof on disk for the next.
func TestALostRoundProvenOnlyPastTheEndOpensReportingItAtEveryStart(t *testing.T) {
	cfg := testConfig(128)
	cfg.CommitDepth = 2
	h := slotHarness(t, 4096, 8, cfg)
	h.put(disklog.Cold, h.write(1, 1, 1))
	h.submit(disklog.Hot, h.write(2, 120, 2))
	h.submit(disklog.Cold, h.write(3, 1, 3))
	h.run()
	acked := h.log.DurableLSN()
	rec := h.eventsOf(disklog.Durable)[1]
	if acked != 3 || rec.LSN != 2 {
		t.Fatalf("acknowledged to LSN %d, the hot lane's record at LSN %d; want 3 and 2", acked, rec.LSN)
	}
	h.writeUnflushed(disklog.Hot, h.write(4, 1, 4))
	h.crashLanding(h.writeUnflushed(disklog.Hot, h.write(5, 1, 5))...)
	h.disk.FlipBit(rec.LBA, 600, 1)
	doubted := -1
	for start := 1; start <= 3; start++ {
		res := h.recover(disklog.ModeOpen)
		if res.err != nil || res.durable != acked || res.lost != 2 || doubted >= 0 && len(res.doubted) != doubted {
			t.Fatalf("start %d: recovered to LSN %d, %v, lost %d, %d writes in doubt; want LSN %d with LSN 2 reported lost, as at every start",
				start, res.durable, res.err, res.lost, len(res.doubted), acked)
		}
		doubted = len(res.doubted)
	}
}

// A round's header turns bad past its first sector after a later round the log keeps named it durable: that record
// proves it lost at every start, so the log opens and reports it rather than refusing the disk.
func TestALostRoundAKeptRoundProvesOpensReportingIt(t *testing.T) {
	cfg := testConfig(128)
	cfg.CommitDepth = 2
	h := slotHarness(t, 4096, 8, cfg)
	h.put(disklog.Cold, h.write(1, 1, 1))
	h.put(disklog.Hot, h.write(2, 120, 2))
	h.put(disklog.Cold, h.write(3, 1, 3))
	acked := h.log.DurableLSN()
	rec := h.eventsOf(disklog.Durable)[1]
	if acked != 3 || rec.LSN != 2 {
		t.Fatalf("acknowledged to LSN %d, the hot lane's record at LSN %d; want 3 and 2", acked, rec.LSN)
	}
	h.disk.Flush()
	h.disk.FlipBit(rec.LBA, 600, 1)
	if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable != acked || res.lost != 2 {
		t.Fatalf("recovered to LSN %d, %v, lost %d; want LSN %d with LSN 2 reported lost", res.durable, res.err, res.lost, acked)
	}
}

// Rounds 2 and 3 are acknowledged together, so round 3's header names only round 1 durable. Round 2 writes one block,
// and its header's first sector rots: that proves it was durable, at every start, so the log opens reporting it lost.
func TestALostRoundItsRottedHeaderProvesOpensReportingIt(t *testing.T) {
	cfg := testConfig(128)
	cfg.CommitDepth = 2
	h := slotHarness(t, 4096, 8, cfg)
	h.put(disklog.Cold, h.write(1, 1, 1))
	h.submit(disklog.Hot, h.write(2, 1, 2))
	h.submit(disklog.Cold, h.write(3, 1, 3))
	h.run()
	acked := h.log.DurableLSN()
	rec := h.eventsOf(disklog.Durable)[1]
	if acked != 3 || rec.LSN != 2 {
		t.Fatalf("acknowledged to LSN %d, the hot lane's record at LSN %d; want 3 and 2", acked, rec.LSN)
	}
	h.disk.Flush()
	rotHeader(h, rec.LBA)
	for start := 1; start <= 2; start++ {
		if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable != acked || res.lost != 2 {
			t.Fatalf("start %d: recovered to LSN %d, %v, lost %d; want LSN %d with LSN 2 reported lost", start, res.durable, res.err, res.lost, acked)
		}
	}
}

// Round 2 and the manifest's record, round 3, are acknowledged together, so no record the log keeps names round 2
// durable. Then round 4 is in flight with round 5, the cold lane's first, which opens a segment whose header names the
// manifest; only 5 lands. Round 2's header turns bad past its first sector. The manifest proves it was durable at
// every start, so no start marks round 5 to keep a proof, and no write is in doubt.
func TestALostRoundTheManifestProvesPutsNoWriteInDoubt(t *testing.T) {
	cfg := testConfig(128)
	cfg.CommitDepth = 4
	h := slotHarness(t, core.BlocksPerChunk, 8, cfg)
	h.put(disklog.Hot, h.write(1, 1, 1))
	h.submit(disklog.Hot, h.write(2, 120, 2))
	h.checkpointRuns(nil, 0)
	acked := h.log.DurableLSN()
	rec := h.eventsOf(disklog.Durable)[1]
	if m := h.log.Manifest(); acked != 3 || rec.LSN != 2 || m.LSN != 3 || h.record(posEvent(h, m)).Record.Durable >= 2 {
		t.Fatalf("acknowledged to LSN %d, the hot lane's record at LSN %d, the manifest at %+v; want 3, 2 and 3 naming 1 durable", acked, rec.LSN, m)
	}
	h.writeUnflushed(disklog.Hot, h.write(4, 1, 4))
	h.crashLanding(h.writeUnflushed(disklog.Cold, h.write(5, 1, 5))...)
	h.disk.FlipBit(rec.LBA, 600, 1)
	for start := 1; start <= 2; start++ {
		res := h.recover(disklog.ModeOpen)
		if res.err != nil || res.durable != acked || res.lost != 2 || len(res.doubted) != 0 || res.manifest.LSN != 3 {
			t.Fatalf("start %d: recovered to LSN %d, %v, lost %d, %d writes in doubt, manifest at LSN %d; want LSN %d with LSN 2 reported lost and nothing in doubt",
				start, res.durable, res.err, res.lost, len(res.doubted), res.manifest.LSN, acked)
		}
	}
}

// Recovery takes a record the log keeps commit_depth past a lost one as no proof of it: a record names durable every
// LSN but its own last commit_depth, as a round goes out only once the one commit_depth before it is durable, which the
// record kept proves as well. Rounds go to random lanes and complete in random order.
func TestARecordNamesDurableAllButItsLastCommitDepthLSNs(t *testing.T) {
	for depth := 1; depth <= 4; depth++ {
		cfg := testConfig(128)
		cfg.CommitDepth = depth
		h := slotHarness(t, core.BlocksPerChunk, 24, cfg)
		r := core.NewRand(uint64(depth))
		for v := uint32(1); v <= 200; v++ {
			h.submit([]disklog.Stream{disklog.Hot, disklog.Cold}[r.Range(0, 1)], h.write(v%16, uint16(r.Range(1, 8)), uint64(v)))
			for len(h.pending) > 0 && r.Chance(2, 3) {
				if i := int(r.Range(0, uint64(len(h.pending)-1))); h.eligible(i) {
					h.step(i)
				}
			}
		}
		h.run()
		for _, ev := range h.eventsOf(disklog.Durable) {
			if d := h.record(ev).Record.Durable; d+uint64(depth) < ev.LSN {
				t.Fatalf("commit_depth %d: the record of LSN %d names only LSN %d durable", depth, ev.LSN, d)
			}
		}
	}
}
