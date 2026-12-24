package disklog_test

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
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

// markedLostRound logs rounds 1 to 3 at commit_depth 2, so rounds 2 and 3 are acknowledged together and round 3's
// header names only round 1 durable. Rounds 4 and 5 are in flight when the power goes, and only 5's record lands.
// Round 2's header turns bad past its first sector, which reads as torn: round 5, two past it, is all that proves it
// was durable. It returns the LSN acknowledged and round 5's header block.
func markedLostRound(t *testing.T) (h *harness, acked uint64, five core.LBA) {
	cfg := testConfig(128)
	cfg.CommitDepth = 2
	h = slotHarness(t, 4096, 8, cfg)
	h.put(disklog.Cold, h.write(1, 1, 1))
	h.submit(disklog.Hot, h.write(2, 120, 2))
	h.submit(disklog.Cold, h.write(3, 1, 3))
	h.run()
	acked = h.log.DurableLSN()
	rec := h.eventsOf(disklog.Durable)[1]
	if acked != 3 || rec.LSN != 2 {
		t.Fatalf("acknowledged to LSN %d, the hot lane's record at LSN %d; want 3 and 2", acked, rec.LSN)
	}
	h.writeUnflushed(disklog.Hot, h.write(4, 1, 4))
	writes := h.writeUnflushed(disklog.Hot, h.write(5, 1, 5))
	h.crashLanding(writes...)
	disklogtest.RotHeader(h.disk, rec.LBA, 600, 1)
	return h, acked, writes[len(writes)-1]
}

// In markedLostRound's case every start opens at round 3 and reports round 2 lost, with the same writes in doubt: the
// first leaves that proof on disk for the next.
func TestALostRoundProvenOnlyPastTheEndOpensReportingItAtEveryStart(t *testing.T) {
	h, acked, _ := markedLostRound(t)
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

// checkpointWhenDue checkpoints, as the log's owner does at its next step, when the log has one due.
func (h *harness) checkpointWhenDue() {
	h.t.Helper()
	if h.log.CheckpointDue() {
		h.checkpointRuns(nil, 0)
	}
}

// In markedLostRound's case the first start marks round 5's header in doubt to keep the proof for the next start, and
// the owner checkpoints when the log asks; then a bit of the mark rots, which reads as a torn header. The next start
// opens at round 3, as acknowledged: the manifest proves it.
func TestAMarkProvingALostRoundThatRotsDropsNothing(t *testing.T) {
	h, acked, five := markedLostRound(t)
	if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable != acked || res.lost != 2 {
		t.Fatalf("start 1: recovered to LSN %d, %v, lost %d; want LSN %d with LSN 2 reported lost", res.durable, res.err, res.lost, acked)
	}
	h.checkpointWhenDue()
	disklogtest.RotHeader(h.disk, five, 100, 1)
	if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable < acked {
		t.Fatalf("start 2, the mark rotted: recovered to LSN %d, %v, lost %d; want LSN %d or past", res.durable, res.err, res.lost, acked)
	}
}

// As TestAMarkProvingALostRoundThatRotsDropsNothing, but the power goes before each write or flush of the checkpoint,
// landing every write since the last flush or none: the start after leaves the checkpoint due until one is done.
func TestAPowerCutDuringTheCheckpointAfterAMarkLeavesItDue(t *testing.T) {
	for k := 0; ; k++ {
		for _, land := range []bool{false, true} {
			h, acked, five := markedLostRound(t)
			h.reopen()
			if err := h.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: runOwner, ReplayLSN: h.log.DurableLSN()}}); err != nil {
				t.Fatal(err)
			}
			if err := h.log.EndCheckpoint(&h.ctx, &h.out); err != nil {
				t.Fatal(err)
			}
			h.absorb()
			for n := 0; len(h.pending) > 0; h.step(0) {
				if a := h.pending[0].act.Kind; a == core.ActDiskWrite || a == core.ActDiskFsync {
					if n++; n > k {
						break
					}
				}
			}
			if len(h.pending) == 0 {
				return
			}
			h.disk.Crash(func(int, core.LBA) bool { return land })
			if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable < acked {
				t.Fatalf("cut before write or flush %d of the checkpoint (landing %v): recovered to LSN %d, %v, lost %d; want LSN %d or past",
					k+1, land, res.durable, res.err, res.lost, acked)
			}
			h.checkpointWhenDue()
			disklogtest.RotHeader(h.disk, five, 100, 1)
			if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable < acked {
				t.Fatalf("cut before write or flush %d of the checkpoint (landing %v), the mark rotted at the next start: recovered to LSN %d, %v, lost %d; want LSN %d or past",
					k+1, land, res.durable, res.err, res.lost, acked)
			}
		}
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
	disklogtest.RotHeader(h.disk, rec.LBA, 600, 1)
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
	disklogtest.RotHeader(h.disk, rec.LBA, 600, 1)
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

// As TestAMarkProvingALostRoundThatRotsDropsNothing, but the checkpoint the log asks for replays from before the lost
// record (an owner whose index still waits on older records): its manifest still proves the lost LSN once the mark
// rots, and no checkpoint is due after it.
func TestACheckpointReplayingFromBeforeTheLostRecordProvesIt(t *testing.T) {
	for _, floor := range []uint64{0, 1, 2} {
		h, acked, five := markedLostRound(t)
		if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable != acked || res.lost != 2 {
			t.Fatalf("start 1: recovered to LSN %d, %v, lost %d; want LSN %d with LSN 2 reported lost", res.durable, res.err, res.lost, acked)
		}
		if !h.log.CheckpointDue() {
			t.Fatal("no checkpoint due after start 1")
		}
		if err := h.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: runOwner, ReplayLSN: floor}}); err != nil {
			t.Fatal(err)
		}
		if err := h.log.EndCheckpoint(&h.ctx, &h.out); err != nil {
			t.Fatal(err)
		}
		h.absorb()
		h.run()
		if h.log.CheckpointDue() {
			t.Fatalf("replay LSN %d: a checkpoint is still due after the one the log asked for", floor)
		}
		disklogtest.RotHeader(h.disk, five, 100, 1)
		if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable < acked {
			t.Fatalf("replay LSN %d, the mark rotted: recovered to LSN %d, %v, lost %d; want LSN %d or past", floor, res.durable, res.err, res.lost, acked)
		}
	}
}

// After the checkpoint the log asked for, nothing is written: no later start asks for another, though no segment
// header names that manifest yet, so the mark stays past the replay floor and held from the cleaner.
func TestNoStartAsksForAnotherCheckpointOnceAManifestProvesTheMark(t *testing.T) {
	h, _, _ := markedLostRound(t)
	h.reopen()
	h.checkpointWhenDue()
	for start := 2; start <= 5; start++ {
		h.reopen()
		if h.log.CheckpointDue() {
			t.Fatalf("start %d, nothing written since the checkpoint: a checkpoint is due again (replay floor %d)", start, h.log.ReplayFloor())
		}
	}
}
