package disklog_test

import (
	"bytes"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// misreads has the drive return zeros or damage for a block, or fail its reads, by how; it adds a block that fails to fail.
func (h *harness) misreads(at core.LBA, how string, fail []core.LBA) []core.LBA {
	switch how {
	case "fails":
		return append(fail, at)
	case "zeros":
		h.wrong[at] = make([]byte, core.BlockSize)
	case "damaged":
		h.wrong[at] = rotted(h.disk.Durable(at), 8, 1)
	}
	return fail
}

// lastVersion is the version of chunk idx that replay delivers last, 0 for none.
func (res *recovered) lastVersion(idx uint32) (last uint64) {
	for _, ev := range res.replayed {
		for _, e := range ev.Entries {
			if e.Chunk == chunkOf(idx) {
				last = e.Version
			}
		}
	}
	return last
}

// unseen is a round in flight at a power cut that the start after it did not see: version 5 of chunk 5, whole on the disk in the cold lane.
type unseen struct {
	*harness
	name string
	heal func()
}

// open is the start that does not see the round. It reports false where the log is refused.
func (u *unseen) open(t *testing.T, acked uint64) bool {
	one := u.recover(disklog.ModeOpen)
	if one.err == nil && (one.durable < acked || one.lastVersion(5) != 0) {
		t.Fatalf("%s: the start sees the round: %v", u.name, one)
	}
	return one.err == nil
}

// judge writes chunk 5 anew n times, in lane, and starts the log with every block reading well: it opens, with the newest version acknowledged.
func (u *unseen) judge(lane disklog.Stream, n int) string {
	want := uint64(0)
	for i := range n {
		want = uint64(20 + i)
		u.put(lane, u.chunkWrite(5, 0, 1, want))
	}
	u.crashLanding()
	u.heal()
	switch res := u.recover(disklog.ModeOpen); {
	case res.err != nil:
		return fmt.Sprintf("%s, %d writes since: a disk that lost nothing is refused: %v", u.name, n, res)
	case res.lastVersion(5) != want:
		return fmt.Sprintf("%s, %d writes since: version %d of the chunk is replayed last, want %d: %v", u.name, n, res.lastVersion(5), want, res)
	}
	return ""
}

// newSegmentMisread has the round open a segment, whose header and first record one start misreads, each in its way. With
// lost, another round is in flight ahead of it and never lands; with rot, that start also loses an acknowledged record for good.
func newSegmentMisread(t *testing.T, cfg disklog.Config, header, record string, lost, rot bool) *unseen {
	h := slotHarness(t, core.BlocksPerChunk, 24, cfg)
	h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
	h.checkpointAll()
	h.put(disklog.Hot, h.chunkWrite(2, 0, 1, 2))
	bad := h.lastHeader()
	h.put(disklog.Hot, h.chunkWrite(4, 0, 1, 4))
	h.put(disklog.Hot, h.chunkWrite(6, 0, 1, 6))
	acked := h.acked()
	drop := core.LBA(0)
	if lost {
		n := len(h.pending)
		h.submit(disklog.Hot, h.chunkWrite(3, 0, 1, 3))
		drop = h.pending[n].act.LBA
	}
	h.submit(disklog.Cold, h.chunkWrite(5, 0, 1, 5))
	h.stepWrites()
	at := h.geo.LBA(h.laneOpen("cold"), 0)
	h.disk.CrashSectors(func(_ int, l core.LBA, _ int) bool { return !lost || l < drop || l > drop+1 })
	h.wrong = map[core.LBA][]byte{}
	fail := h.misreads(at+1, record, h.misreads(at, header, nil))
	if rot {
		h.wrong[bad] = rotted(h.disk.Durable(bad), 60, 1)
	}
	failed := h.failReads(fail...)
	u := &unseen{harness: h, heal: func() { failed(); clear(h.wrong) }}
	u.name = fmt.Sprintf("commit_depth %d, header %s, record %s, another round lost %v, a record rotted %v", cfg.CommitDepth, header, record, lost, rot)
	if !u.open(t, acked) {
		return nil
	}
	return u
}

func eachNewSegmentMisread(t *testing.T, plants disklog.Plants) (opened int, bad []string) {
	reads := []string{"fails", "zeros", "damaged"}
	for i := range len(reads) * len(reads) * 3 * 2 * 4 * 2 {
		header, record, depth := reads[i%3], reads[i/3%3], 1+i/9%3
		rot, writes, lane := i/27%2 == 1, i/54%4, []disklog.Stream{disklog.Hot, disklog.Cold}[i/216]
		cfg := testConfig(0)
		cfg.CommitDepth, cfg.Plants = depth, plants
		u := newSegmentMisread(t, cfg, header, record, depth > 1, rot)
		if u == nil {
			continue
		}
		opened++
		if s := u.judge(lane, writes); s != "" {
			bad = append(bad, s)
			if plants.LSNsGivenAgain {
				break
			}
		}
	}
	return opened, bad
}

// A round in flight at a power cut opens a segment and lands whole. One start misreads the segment's header and that record, in any way, beside a
// lost record or not, and opens. Every later start opens, without the round, and with each write acknowledged since.
func TestARoundInANewSegmentThatAStartDidNotSeeStaysGone(t *testing.T) {
	t.Parallel()
	opened, bad := eachNewSegmentMisread(t, disklog.Plants{})
	if len(bad) > 0 {
		t.Fatalf("%d of %d: %s", len(bad), opened, bad[0])
	}
	t.Logf("%d opened past it", opened)
	if _, bad = eachNewSegmentMisread(t, disklog.Plants{LSNsGivenAgain: true}); len(bad) == 0 {
		t.Fatal("with no record of a start's own, every disk opens without the round")
	}
	t.Logf("with no record of a start's own: %s", bad[0])
}

// eachTornRoundMisread has two rounds in flight behind a checkpoint in one segment, of which each lands in part, and the next start misread
// that segment's header, so that it sets the segment aside.
func eachTornRoundMisread(t *testing.T, plants disklog.Plants) (opened int, bad []string) {
	lands := []struct {
		name string
		on   func(block, sector int) bool
	}{
		{"nothing", func(int, int) bool { return false }},
		{"the first sector", func(b, s int) bool { return b == 0 && s == 0 }},
		{"all but the first sector", func(b, s int) bool { return b != 0 || s != 0 }},
		{"the header block", func(b, _ int) bool { return b == 0 }},
		{"all but the header block", func(b, _ int) bool { return b != 0 }},
		{"all", func(int, int) bool { return true }},
	}
	for i := range len(lands) * len(lands) * 3 * 2 * 2 {
		first, second := lands[i%6], lands[i/6%6]
		header, writes, lane := []string{"fails", "zeros", "damaged"}[i/36%3], 1+i/108%2, []disklog.Stream{disklog.Hot, disklog.Cold}[i/216]
		cfg := testConfig(0)
		cfg.CommitDepth, cfg.Plants = 2, plants
		h := slotHarness(t, core.BlocksPerChunk, 24, cfg)
		h.put(disklog.Cold, h.chunkWrite(1, 0, 1, 1))
		h.checkpointAll()
		h.put(disklog.Hot, h.chunkWrite(2, 0, 1, 2))
		acked, n := h.acked(), len(h.pending)
		h.submit(disklog.Cold, h.chunkWrite(3, 0, 4, 3))
		m := len(h.pending)
		h.submit(disklog.Cold, h.chunkWrite(5, 0, 1, 5))
		lo, hi := h.pending[n].act.LBA, h.pending[m].act.LBA
		h.stepWrites()
		h.disk.CrashSectors(func(_ int, l core.LBA, s int) bool {
			return l < lo || l < hi && first.on(int(l-lo), s) || l >= hi && second.on(int(l-hi), s)
		})
		h.wrong = map[core.LBA][]byte{}
		failed := h.failReads(h.misreads(h.geo.LBA(h.laneOpen("cold"), 0), header, nil)...)
		u := &unseen{harness: h, heal: func() { failed(); clear(h.wrong) }}
		u.name = fmt.Sprintf("of the first round %s landed, of the second %s, header %s", first.name, second.name, header)
		if !u.open(t, acked) {
			continue
		}
		opened++
		s := u.judge(lane, writes)
		if last := h.last[len(h.last)-1]; s == "" && first.name != "all" && second.name != "all" && len(last.outranked) > 0 {
			s = fmt.Sprintf("%s: a round the power tore is called lost: %v, outranked %v", u.name, last, last.outranked)
		}
		if s != "" {
			bad = append(bad, s)
			if plants.LSNsGivenAgain {
				break
			}
		}
	}
	return opened, bad
}

// Two rounds in flight at a power cut land in part, in a segment whose header the next start misreads, and so sets aside with neither seen. Every
// later start opens, without them, and with each write acknowledged since.
func TestARoundTornInASegmentSetAsideStaysGone(t *testing.T) {
	t.Parallel()
	opened, bad := eachTornRoundMisread(t, disklog.Plants{})
	if len(bad) > 0 {
		t.Fatalf("%d of %d: %s", len(bad), opened, bad[0])
	}
	t.Logf("%d opened past them", opened)
	if _, bad = eachTornRoundMisread(t, disklog.Plants{LSNsGivenAgain: true}); len(bad) == 0 {
		t.Fatal("with no record of a start's own, every disk opens without the rounds")
	}
	t.Logf("with no record of a start's own: %s", bad[0])
}

// A start's own record goes behind the mark of a round in doubt that opened the segment. The next start misreads both blocks in front, and so writes one of
// the same LSN in the segment before, of its lane or the cold one. The two say the same: every later start opens, with each write acknowledged behind either.
func TestTwoStartsRecordsOfOneLSNAreNoCorruption(t *testing.T) {
	t.Parallel()
	for i := range 3 * 3 * 3 * 2 {
		header, record, writes := []string{"fails", "zeros", "damaged"}[i%3], []string{"fails", "zeros", "damaged"}[i/3%3], i/9%3
		live, name := disklog.Hot, "hot"
		if i >= 27 {
			live, name = disklog.Cold, "cold"
		}
		h := slotHarness(t, 64, 24, testConfig(0))
		h.byLog = true
		h.put(live, h.chunkWrite(1, 0, 50, 1))
		first := h.laneOpen(name)
		h.submit(disklog.Hot, h.chunkWrite(2, 0, 20, 2))
		h.stepWrites()
		second := h.laneOpen("hot")
		head := h.geo.LBA(second, 0)
		h.disk.CrashSectors(func(_ int, l core.LBA, _ int) bool { return l != head+10 })
		if one := h.recover(disklog.ModeOpen); one.err != nil || h.laneOpen("hot") != second || h.log.DurableLSN() != one.durable+1 {
			t.Fatalf("setup: %v, hot in segment %d, want %d with the start's record at LSN %d", one, h.laneOpen("hot"), second, one.durable+1)
		}
		own := h.log.DurableLSN()
		h.crashLanding()
		h.wrong = map[core.LBA][]byte{}
		healReads := h.failReads(h.misreads(head+1, record, h.misreads(head, header, nil))...)
		two := h.recover(disklog.ModeOpen)
		if header == "zeros" && record == "zeros" && (two.err != nil || h.log.DurableLSN() != own || h.laneOpen(name) != first) {
			t.Fatalf("setup: %v, the lane in segment %d up to LSN %d, want %d and %d", two, h.laneOpen(name), h.log.DurableLSN(), first, own)
		}
		for v := range uint32(writes) {
			if two.err == nil {
				h.put(live, h.chunkWrite(10+v, 0, 1, 10))
			}
		}
		h.crashLanding()
		healReads()
		clear(h.wrong)
		res := h.recover(disklog.ModeOpen)
		if res.err != nil || !res.holds(1) || len(res.outranked) > 0 {
			t.Errorf("header %s, record %s, %d writes since in lane %s: %v, outranked %v, after %v", header, record, writes, name, res, lsnsOf(res.outranked), two)
		}
		for v := range uint32(writes) {
			if two.err == nil && !res.holds(10+v) {
				t.Errorf("header %s, record %s: write %d of %d since in lane %s is gone: %v after %v", header, record, v, writes, name, res, two)
			}
		}
	}
}

// A power cut leaves a segment with a header and no record, or one that no start sees. One start misreads both blocks, takes the segment for a free one, and a checkpoint says so. The
// next start reads it well, and misreads the one round that names that checkpoint, so it starts from the one before. No write it acknowledges is in that
// segment, which the start after it, from the newer checkpoint, skips.
func TestALaneDoesNotGoOnInASegmentThatACheckpointCallsFree(t *testing.T) {
	t.Parallel()
	for i := range 8 {
		how, other, whole := []string{"zeros", "damaged"}[i%2], i/2%2 == 1, i/4 == 1
		h := slotHarness(t, 64, 24, testConfig(0))
		h.put(disklog.Hot, h.chunkWrite(1, 0, 50, 1))
		dead := h.laneOpen("hot")
		h.put(disklog.Hot, h.chunkWrite(8, 0, 50, 8))
		h.checkpointAll()
		h.put(disklog.Cold, h.chunkWrite(2, 0, 1, 2))
		h.submit(disklog.Hot, h.chunkWrite(3, 0, 20, 3))
		h.stepWrites()
		opened := h.geo.LBA(h.laneOpen("hot"), 0)
		h.disk.CrashSectors(func(_ int, l core.LBA, _ int) bool { return whole || l == opened })
		h.wrong = map[core.LBA][]byte{}
		h.misreads(opened, how, nil)
		if whole {
			h.misreads(opened+1, how, nil)
		}
		one := h.recover(disklog.ModeOpen)
		if one.err != nil {
			t.Fatalf("setup: header %s: %v", how, one)
		}
		if other { // another segment, opened since
			h.put(disklog.Cold, h.chunkWrite(6, 0, 61, 6))
		}
		disklog.FreeSegment(h.log, dead, true)
		h.checkpointAll()
		h.submit(disklog.Cold, h.chunkWrite(7, 0, 61, 7))
		h.stepWrites()
		names := h.geo.LBA(h.laneOpen("cold"), 0)
		h.disk.CrashSectors(func(int, core.LBA, int) bool { return true })
		clear(h.wrong)
		h.misreads(names+1, how, h.misreads(names, how, nil))
		if two := h.recover(disklog.ModeOpen); two.err != nil || !two.holds(2) || two.holds(7) {
			t.Fatalf("header %s, another segment opened %v, a round landed %v: %v", how, other, whole, two)
		}
		h.put(disklog.Hot, h.chunkWrite(4, 0, 1, 4))
		h.put(disklog.Hot, h.chunkWrite(5, 0, 1, 5))
		h.crashLanding()
		clear(h.wrong)
		if res := h.recover(disklog.ModeOpen); res.err != nil || !res.holds(4) || !res.holds(5) {
			t.Errorf("header %s, another segment opened %v, a round landed %v: two acknowledged writes, then %v", how, other, whole, res)
		}
	}
}

// The power fails as a round opens the log's first segment, its header landed and no more. The start uses the segment again, for its own record, and then
// the drive returns the header from before over that. The next start says that a record is gone from under its header.
func TestARecordUnderTheHeaderOfAnEarlierUseIsNamed(t *testing.T) {
	t.Parallel()
	h := slotHarness(t, 64, 24, testConfig(0))
	h.submit(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
	h.stepWrites()
	header := h.geo.LBA(h.laneOpen("hot"), 0)
	h.disk.CrashSectors(func(_ int, l core.LBA, _ int) bool { return l == header })
	before := bytes.Clone(h.read(header, 1))
	if res := h.recover(disklog.ModeOpen); res.err != nil || h.log.DurableLSN() != 1 || bytes.Equal(h.read(header, 1), before) {
		t.Fatalf("setup: %v, the segment opened again %v", res, !bytes.Equal(h.read(header, 1), before))
	}
	h.disk.Put(header, before)
	h.disk.CrashSectors(func(int, core.LBA, int) bool { return true })
	if res := h.recover(disklog.ModeOpen); res.err == nil && res.durable == 0 && res.headerless != 1 {
		t.Errorf("LSN 1 is gone with no word: %v, under no header %d", res, res.headerless)
	}
}

// A round in flight opens a segment that one start does not see, and the next one does. Later the lane goes on in the segment before, as a start misreads that
// header, or in one opened since. The start after replays the lane from where it went on, not from the segment of the round.
func TestALaneIsReplayedPastTheSegmentOfAnUnseenRound(t *testing.T) {
	t.Parallel()
	refused, cases := 0, 3*2*2*3
	for i := range cases {
		header, seen, opens, depth := []string{"fails", "zeros", "damaged"}[i%3], i/3%2 == 1, i/6%2 == 1, 1+i/12
		cfg := testConfig(0)
		cfg.CommitDepth = depth
		h := slotHarness(t, 256, 24, cfg)
		h.byLog = true // so that a checkpoint covers each LSN before it
		h.put(disklog.Hot, h.chunkWrite(1, 0, 200, 1))
		dead := h.laneOpen("hot")
		h.put(disklog.Hot, h.chunkWrite(2, 0, 60, 2))
		h.checkpointAll()
		h.put(disklog.Hot, h.chunkWrite(3, 0, 60, 3))
		h.crashLanding()
		if res := h.recover(disklog.ModeOpen); res.err != nil {
			t.Fatal(res)
		}
		h.submit(disklog.Hot, h.chunkWrite(5, 0, 200, 5))
		h.stepWrites()
		round := h.geo.LBA(h.laneOpen("hot"), 0)
		h.disk.CrashSectors(func(int, core.LBA, int) bool { return true })
		name := fmt.Sprintf("header %s, the round seen by a start between %v, the lane opens a segment %v, commit_depth %d", header, seen, opens, depth)
		h.wrong = map[core.LBA][]byte{}
		h.misreads(round+1, "zeros", h.misreads(round, "zeros", nil))
		if res := h.recover(disklog.ModeOpen); res.err != nil || res.holds(5) {
			t.Fatalf("%s: %v", name, res)
		}
		heal := func() {}
		if seen {
			h.crashLanding()
			clear(h.wrong)
			if res := h.recover(disklog.ModeOpen); res.err != nil || res.holds(5) {
				t.Fatalf("%s: %v", name, res)
			}
			disklog.FreeSegment(h.log, dead, true)
			h.checkpointAll()
			h.put(disklog.Cold, h.chunkWrite(6, 0, 1, 6)) // names the checkpoint, so the hot lane need not open a segment to
			h.crashLanding()
			heal = h.failReads(h.misreads(round, header, nil)...)
			if res := h.recover(disklog.ModeOpen); res.err != nil {
				refused++
				continue
			}
		}
		if opens {
			h.put(disklog.Hot, h.chunkWrite(4, 0, 1, 4)) // has the checkpoint pass the round's LSN
			if !seen {
				disklog.FreeSegment(h.log, dead, true)
			}
			h.checkpointAll()
		}
		h.put(disklog.Hot, h.chunkWrite(8, 0, 1, 8))
		h.put(disklog.Hot, h.chunkWrite(9, 0, 1, 9))
		h.crashLanding()
		heal()
		clear(h.wrong)
		if res := h.recover(disklog.ModeOpen); res.err != nil || !res.holds(8) || !res.holds(9) || res.holds(5) {
			t.Errorf("%s: %v, want chunks 8 and 9, and not 5", name, res)
		}
	}
	if refused > cases/4 {
		t.Errorf("%d of %d disks refused at the start that misreads the header alone", refused, cases)
	}
}

// Two records are lost at one start, which leaves a dead header for each, in front of an acknowledged one that reads whole. At the next both dead
// headers read as zeros. The start's own record still names the lost ones durable, so this one does not end the log before them with no word.
func TestARecordBehindTwoLostOnesIsNotDroppedUnsaid(t *testing.T) {
	t.Parallel()
	for _, given := range []bool{true, false} {
		for writes := range 3 {
			cfg := testConfig(0)
			cfg.CommitDepth, cfg.Plants.LSNsGivenAgain = 4, given
			h := slotHarness(t, core.BlocksPerChunk, 24, cfg)
			h.byLog = true
			h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
			var at []core.LBA
			for v := uint32(2); v <= 4; v++ {
				n := len(h.pending)
				h.submit(disklog.Hot, h.chunkWrite(v, 0, 1, uint64(v)))
				at = append(at, h.pending[n].act.LBA)
			}
			h.run()
			h.crashLanding()
			h.wrong = map[core.LBA][]byte{}
			h.misreads(at[1], "damaged", h.misreads(at[0], "damaged", nil))
			if one := h.recover(disklog.ModeOpen); one.err != nil || !slices.Equal(lostLSNs(one), []uint64{2, 3}) || !one.holds(4) {
				t.Fatalf("setup: %v, want LSN 2 and 3 lost and 4 kept", one)
			}
			for i := range writes {
				h.put(disklog.Hot, h.chunkWrite(uint32(10+i), 0, 1, 10))
			}
			h.crashLanding()
			h.misreads(at[1], "zeros", h.misreads(at[0], "zeros", nil))
			two := h.recover(disklog.ModeOpen)
			unsaid := two.err == nil && len(two.lostRecords) == 0
			if want := given && writes == 0; unsaid != want {
				t.Fatalf("no record of a start's own %v, %d writes since: %v; dropped with no word %v, want %v", given, writes, two, unsaid, want)
			}
		}
	}
}

// On a disk with no block free for an empty record outside the reserve, a start opens the log without one, and the log goes on once a segment is free.
func TestAFullDiskOpensWithNoRecordOfTheStart(t *testing.T) {
	t.Parallel()
	cfg := mergeConfig(1)
	cfg.NoReserve, cfg.Reserve = false, 8
	h := slotHarness(t, 64, 40, cfg)
	h.byLog = true
	fits := func(s disklog.Stream, n uint16, v uint32) bool {
		failed := len(h.eventsOf(disklog.Failed))
		h.put(s, h.chunkWrite(v, 0, n, uint64(v)))
		return len(h.eventsOf(disklog.Failed)) == failed
	}
	v := uint32(1)
	h.put(disklog.Hot, h.chunkWrite(v, 0, 40, uint64(v)))
	for _, n := range []uint16{40, 10, 1} {
		for _, s := range []disklog.Stream{disklog.Hot, disklog.Cold} {
			for v++; fits(s, n, v); v++ {
			}
		}
	}
	h.checkpointAll()
	for starts := 0; ; starts++ {
		acked := h.log.DurableLSN()
		h.crashLanding()
		if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable != acked {
			t.Fatalf("start %d: %v, want LSN %d", starts, res, acked)
		}
		if h.log.DurableLSN() == acked {
			break
		}
		if starts == 64 {
			t.Fatal("64 starts of a full disk each found room for a record of their own")
		}
	}
	if v++; fits(disklog.Hot, 1, v) {
		t.Fatal("setup: the disk is not full")
	}
	open := h.log.Lanes(nil)
	for seg := uint32(1); disklog.FreeSegments(h.log) <= int(h.log.Reserve()); seg++ {
		if u, _ := h.log.Usage(seg); u.State == disklog.SegmentUsed && !slices.ContainsFunc(open, func(v disklog.LaneView) bool { return v.Segment == seg }) {
			disklog.FreeSegment(h.log, seg, true)
		}
	}
	if v++; !fits(disklog.Hot, 1, v) {
		t.Fatal("a write fails with a segment free outside the reserve")
	}
}

// The rounds in flight fill one segment and open the next, and a start sees neither. Its own record opens the first of them again, as the lane has no
// room, so the lane holds the round behind first, then the log's records from its LSN on. The start after replays those.
func TestALaneIsReplayedPastRoundsThatFilledASegmentUnseen(t *testing.T) {
	t.Parallel()
	opened := 0
	for i := range 3 * 3 * 2 {
		how, writes, both := []string{"zeros", "damaged", "fails"}[i%3], i/3%3, i/9 == 1
		cfg := testConfig(0)
		cfg.CommitDepth = 3
		h := slotHarness(t, 64, 24, cfg)
		h.put(disklog.Hot, h.chunkWrite(8, 0, 62, 1))
		acked, full := h.acked(), h.laneOpen("hot")
		h.submit(disklog.Hot, h.chunkWrite(5, 0, 40, 5))
		h.submit(disklog.Hot, h.chunkWrite(5, 0, 40, 6))
		if both {
			h.submit(disklog.Cold, h.chunkWrite(6, 0, 40, 6))
		}
		h.stepWrites()
		h.disk.CrashSectors(func(int, core.LBA, int) bool { return true })
		h.wrong = map[core.LBA][]byte{}
		var fail []core.LBA
		for s := full + 1; len(h.disk.Durable(h.geo.LBA(s, 0))) > 0; s++ {
			fail = h.misreads(h.geo.LBA(s, 1), how, h.misreads(h.geo.LBA(s, 0), how, fail))
		}
		failed := h.failReads(fail...)
		u := &unseen{harness: h, name: fmt.Sprintf("headers and records %s, a round in the cold lane too %v", how, both), heal: func() { failed(); clear(h.wrong) }}
		if !u.open(t, acked) {
			continue
		}
		opened++
		if s := u.judge(disklog.Hot, writes); s != "" {
			t.Error(s)
		}
	}
	if opened < 6 {
		t.Errorf("%d disks opened without the rounds", opened)
	}
}
