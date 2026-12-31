package disklog_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

type resumeSeen struct {
	aside, refused, healed, dropped, lost, unsaid, outranked, stopped int
	// steady has no start misread a block.
	steady bool
}

// misreadHeads has reads of the first blocks of one or two segments fail, or return damage or zeros, until heal: of the header, mostly of a segment
// behind the replay point, which a start sets aside; or with flying, mostly of both blocks, one read, of a segment that a round of the power cut opened,
// so that the start sees nothing there. It reports the segments whose first record is among them, and those whose header is.
func (h *harness) misreadHeads(r *core.Rand, flying bool) (said string, records, headers []uint32, heal func()) {
	var used, behind, fresh []uint32
	for s := uint32(1); s < h.geo.SegmentCount; s++ {
		u, _ := h.log.Usage(s)
		switch {
		case h.disk.Durable(h.geo.LBA(s, 0)) == nil || u.State == disklog.SegmentSlot:
			continue
		case u.State == disklog.SegmentUsed && u.Newest <= h.log.ReplayFloor() && u.Newest > 0:
			behind = append(behind, s)
		case u.Newest == 0 || u.Newest > h.log.DurableLSN():
			fresh = append(fresh, s)
		}
		used = append(used, s)
	}
	var fail []core.LBA
	h.wrong = map[core.LBA][]byte{}
	for range r.Range(1, 2) {
		from, blocks, hows := used, uint64(1), []string{"fails", "damaged", "zeros"}
		switch {
		case flying && len(fresh) > 0 && r.Chance(3, 4):
			from, blocks, hows = fresh, 3, []string{"zeros", "zeros", "damaged"}
		case flying:
			blocks = 1 + r.Below(3)
		case len(behind) > 0 && r.Chance(5, 6):
			from = behind
		}
		s := from[r.Below(uint64(len(from)))]
		for b := range core.LBA(2) {
			how := hows[r.Below(3)]
			if at := h.geo.LBA(s, uint32(b)); blocks>>b&1 != 0 && h.disk.Durable(at) != nil {
				fail = h.misreads(at, how, fail)
				said += fmt.Sprintf(" %d+%d %s", s, b, how)
				if b == 1 {
					records = append(records, s)
				} else {
					headers = append(headers, s)
				}
			}
		}
	}
	healReads := h.failReads(fail...)
	return said, records, headers, func() { healReads(); clear(h.wrong) }
}

// freeBehind frees a segment behind the replay point that no lane has open, as the cleaner does, so that a lane opens it over old records.
func (h *harness) freeBehind() (seg uint32) {
	lanes := h.log.Lanes(nil)
	for s := uint32(1); s < h.geo.SegmentCount; s++ {
		u, _ := h.log.Usage(s)
		if u.State == disklog.SegmentUsed && u.Newest > 0 && u.Newest <= h.log.ReplayFloor() && s != h.log.Manifest().Segment && disklog.LivePieces(h.log, s) == 0 &&
			!slices.ContainsFunc(lanes, func(v disklog.LaneView) bool { return v.Segment == s }) {
			disklog.FreeSegment(h.log, s, true)
			return s
		}
	}
	return 0
}

// runResume writes a log on two of its lanes, with checkpoints among the writes, and starts it five times, some misreading the first blocks of
// segments, which read well at the next. A start that misreads none opens with every acknowledged write; one that does opens so, refuses, or says what
// it dropped or lost, but for the newest rounds from a first record misread on, which nothing names. No start brings back a write that one before
// opened without. With flying, each start comes after a power cut that lands in part what is in flight, commit_depth varies, and segments are freed
// and used again.
func runResume(t *testing.T, seed uint64, flying bool, plant func(*disklog.Recovery), plants disklog.Plants, seen *resumeSeen) (err error) {
	r := core.NewRand(sim.Salted(seed))
	cfg := mergeConfig(1)
	if cfg.Plants = plants; flying {
		cfg.CommitDepth = int(r.Range(1, 3))
	}
	segment := uint32(core.BlocksPerChunk)
	if flying {
		segment = 256
	}
	h := slotHarness(t, segment, 40, cfg)
	h.plant, h.byLog = plant, true
	lanes, v, said := resumeLanes(), uint32(0), fmt.Sprintf("\ncommit_depth %d", cfg.CommitDepth)
	most := 2
	if flying {
		most = int(r.Range(1, 2))
		lanes = slices.DeleteFunc(lanes, func(l resumeLane) bool { return l.name == "slot" }) // a slot is a chunk, longer than these segments
	}
	for len(lanes) > most {
		i := int(r.Below(uint64(len(lanes))))
		lanes = slices.Delete(lanes, i, i+1)
	}
	acked := map[uint32]uint64{} // the LSN each chunk was acknowledged by, for the lanes whose records replay delivers
	gone := map[uint32]bool{}    // the chunks a start opened without
	own := map[uint64]bool{}     // the LSNs of starts' own records
	pieces := map[uint64]bool{}  // the LSNs of a checkpoint's records
	segOf := map[uint64]uint32{}
	noted := uint64(0) // the newest LSN whose record the test knows
	missed := false    // whether a start misread a block
	h.unwinds = true
	defer func() {
		stop := recover()
		if stop == nil {
			return
		}
		misread, ok := stop.(*disklog.MisreadError)
		if !ok {
			panic(stop)
		}
		seen.stopped++
		if !missed {
			err = fmt.Errorf("a disk of which no start misread a block stops: %w%s", misread, said)
			return
		}
		h.failWhen, h.wrong = nil, nil
		h.crashLanding()
		res := h.recover(disklog.ModeOpen)
		if res.err != nil {
			err = fmt.Errorf("the log stops, %w, and the next start refuses the disk: %v%s", misread, res, said)
			return
		}
		lost := func(idx uint32, lsn uint64) bool {
			return slices.ContainsFunc(slices.Concat(res.outranked, res.lostRecords), func(l disklog.LostRecord) bool {
				return l.LSN == lsn || slices.ContainsFunc(l.Entries, func(e disklog.Entry) bool { return e.Chunk == chunkOf(idx) })
			})
		}
		for idx, lsn := range acked {
			if lsn > res.replayLSN && !res.holds(idx) && !lost(idx, lsn) {
				err = fmt.Errorf("the log stops, %w, and the next start says nothing of chunk %d, acknowledged as LSN %d: %v%s", misread, idx, lsn, res, said)
			}
		}
	}()
	h.onEvent = func(ev disklog.Event) {
		if ev.Kind == disklog.Durable {
			segOf[ev.LSN], own[ev.LSN] = ev.Segment, false
			noted = ev.LSN
			pieces[ev.LSN] = !slices.ContainsFunc(ev.Entries, func(e disklog.Entry) bool { return e.Kind != disklog.EntryBlob })
		}
	}
	round := func(n uint64) {
		for range n {
			v++
			l := lanes[r.Below(uint64(len(lanes)))]
			l.write(h, v, []uint16{1, 1, 8, 100}[r.Below(4)])
			said += fmt.Sprintf("\nlane %s: chunk %d, LSN %d in segment %d", l.name, v, h.acked(), h.laneOpen(l.name))
			if l.name != "clean" && l.name != "merge 1" {
				acked[v] = h.acked()
			}
			if r.Chance(1, 3) {
				h.checkpointAll()
				said += fmt.Sprintf("\ncheckpoint at LSN %d", h.acked())
				if flying && r.Chance(1, 2) {
					said += fmt.Sprintf(", segment %d freed", h.freeBehind())
				}
			}
		}
	}
	cut := func() (sent []uint32) {
		if !flying {
			h.crashLanding()
			return nil
		}
		for range r.Range(0, uint64(cfg.CommitDepth)) {
			v++
			s := []disklog.Stream{disklog.Hot, disklog.Cold}[r.Below(2)]
			h.submit(s, h.chunkWrite(v, 0, []uint16{1, 5, 200}[r.Below(3)], uint64(v)))
			sent = append(sent, v)
			said += fmt.Sprintf("\nin flight on stream %d: chunk %d", s, v)
		}
		h.stepWrites()
		lands := []uint64{0, 1, 2, 3, 4, 4, 4, 4}[r.Below(8)]
		h.disk.CrashSectors(func(int, core.LBA, int) bool { return r.Chance(lands, 4) })
		return sent
	}
	if flying { // else a start's own record may be the first of a new segment, and hidden by the one bad read that hides the rounds behind it
		v++
		h.put(disklog.Cold, h.chunkWrite(v, 0, 1, uint64(v)))
		acked[v] = h.acked()
	}
	round(r.Range(3, 8))
	for n := range 5 {
		durable, heal, misread := h.acked(), func() {}, r.Chance(1, 2) && !seen.steady
		for ; noted < durable; noted++ {
			own[noted+1] = true // The log named a checkpoint by itself, in a record that tells nobody anything.
		}
		sent := cut()
		var bad string
		var records, headers []uint32
		if misread {
			bad, records, headers, heal = h.misreadHeads(r, flying)
		}
		res := h.recover(disklog.ModeOpen)
		said += fmt.Sprintf("\nstart %d, misreading [%s ]: %v, quarantined %v", n+1, bad, res, res.quarantined)
		if res.err != nil && misread {
			seen.refused++
			heal()
			res, misread, records = h.recover(disklog.ModeOpen), false, nil
			said += fmt.Sprintf("\nagain, misreading none: %v", res)
		}
		if res.err != nil {
			return fmt.Errorf("a disk that lost nothing is refused: %w%s", res.err, said)
		}
		if len(res.outranked) > 0 && !missed {
			return fmt.Errorf("a disk of which no start misread a block is said to have lost %v%s", lsnsOf(res.outranked), said)
		}
		seen.outranked += len(res.outranked)
		missed = missed || misread || bad != ""
		inMisread := func(l disklog.LostRecord) bool { return slices.Contains(headers, segOf[l.LSN]) }
		if len(res.lostRecords) > 0 && (len(records) > 0 || !slices.ContainsFunc(res.lostRecords, func(l disklog.LostRecord) bool { return !inMisread(l) }) || !slices.ContainsFunc(res.lostRecords, func(l disklog.LostRecord) bool { return !own[l.LSN] && !pieces[l.LSN] })) {
			seen.lost++
			heal()
			h.crashLanding()
			// With flying, a round unseen may name the record lost, a checkpoint's, and the disk is refused.
			if res = h.recover(disklog.ModeOpen); res.err != nil && !flying {
				return fmt.Errorf("a disk that opened past a lost record is refused: %w%s", res.err, said)
			}
			return nil
		}
		next := res.durable + 1
		for ; next <= durable && segOf[next] == 0; next++ {
		}
		for durable > res.durable && own[durable] && (segOf[durable] == 0 && misread || slices.Contains(slices.Concat(headers, records), segOf[durable])) {
			durable-- // Nobody was told of a record of the log's own, which this start misread.
		}
		if misread && res.headerless != 0 && (len(records) > 0 || durable-min(res.durable, durable) <= uint64(h.cfg.CommitDepth)) || slices.Contains(records, segOf[next]) {
			for ; durable > res.durable; durable-- {
				if !own[durable] {
					seen.unsaid++
					return nil // The newest acknowledged rounds went unread. What later starts make of them is not promised.
				}
			}
		}
		if res.durable < durable || len(res.lostRecords) > 0 {
			return fmt.Errorf("opened at LSN %d of %d acknowledged, %d lost%s", res.durable, durable, len(res.lostRecords), said)
		}
		for idx, lsn := range acked {
			if lsn > res.replayLSN && !res.holds(idx) {
				return fmt.Errorf("chunk %d, acknowledged as LSN %d, is gone%s", idx, lsn, said)
			}
		}
		for idx := range gone {
			i := slices.IndexFunc(res.replayed, func(ev disklog.Event) bool {
				return slices.ContainsFunc(ev.Entries, func(e disklog.Entry) bool { return e.Chunk == chunkOf(idx) })
			})
			if i >= 0 && misread && own[res.replayed[i].LSN] && slices.Contains(slices.Concat(headers, records), segOf[res.replayed[i].LSN]) {
				seen.unsaid++
				return nil // This start misread the record that the one before wrote over the round's LSN, or its segment's header: docs/design/lost-records.md, "Open".
			}
			if i >= 0 {
				return fmt.Errorf("chunk %d, which an earlier start opened without, is back%s", idx, said)
			}
		}
		for _, idx := range sent {
			i := slices.IndexFunc(res.replayed, func(ev disklog.Event) bool {
				return slices.ContainsFunc(ev.Entries, func(e disklog.Entry) bool { return e.Chunk == chunkOf(idx) })
			})
			if i < 0 {
				gone[idx] = true
				seen.dropped++
			} else {
				acked[idx] = res.replayed[i].LSN
			}
		}
		if misread && len(res.quarantined) > 0 {
			seen.aside++
		}
		for s := uint32(1); s < h.geo.SegmentCount; s++ {
			if u, _ := h.log.Usage(s); u.Newest == h.log.DurableLSN() {
				segOf[u.Newest], own[u.Newest] = s, true // the start's own record
			}
		}
		noted = h.log.DurableLSN()
		round(r.Below(5))
		if misread {
			seen.healed++
			heal()
		}
	}
	return nil
}

// A write acknowledged after a start that misread segment headers is there at every later start, however well those read by then.
func TestWritesSinceAStartThatMisreadHeadersAreKept(t *testing.T) {
	t.Parallel()
	var seen resumeSeen
	run := func(seed uint64) {
		if err := runResume(t, seed, false, nil, disklog.Plants{}, &seen); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	}
	seeds.Run(t, 1, 40, run)
	if !seeds.Meet(t, 41, seeds.For(50, 100), func() bool {
		return seen.aside > 0 && seen.refused > 0 && seen.healed > 0
	}, run) {
		t.Fatalf("the seeds missed a case: %+v", seen)
	}
}

// A lane that goes on in a segment older than one a start set aside loses such a write at some seed.
func TestALaneGoingOnBehindASegmentSetAsideIsCaught(t *testing.T) {
	t.Parallel()
	if !seeds.Catch(t, nil, 93, seeds.For(9, 400), func(seed uint64) (bool, error) {
		return runResume(t, seed, false, disklog.ResumesBehind, disklog.Plants{}, &resumeSeen{}) != nil, nil
	}) {
		t.Error("every seed kept every write")
	}
}

// Rounds in flight at a power cut, which a start may misread every trace of, never come back once it opened without them, nor have the disk refused.
func TestARoundThatAStartOpenedWithoutNeverComesBack(t *testing.T) {
	t.Parallel()
	var seen resumeSeen
	run := func(seed uint64) {
		if err := runResume(t, seed, true, nil, disklog.Plants{}, &seen); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	}
	seeds.Run(t, 1, 40, run)
	if !seeds.Meet(t, 41, seeds.For(50, 100), func() bool { return seen.dropped > 0 && seen.lost > 0 && seen.refused > 0 && seen.healed > 0 }, run) {
		t.Fatalf("the seeds missed a case: %+v", seen)
	}
}

// With no block misread, no start finds a whole record from before another start and calls it lost: a power cut leaves none.
func TestNoRecordIsOutrankedWithoutAMisread(t *testing.T) {
	t.Parallel()
	seen := resumeSeen{steady: true}
	seeds.Run(t, 1, 40, func(seed uint64) {
		if err := runResume(t, seed, true, nil, disklog.Plants{}, &seen); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		if err := runCutStarts(t, seed); err != nil {
			t.Fatalf("seed %d, starts cut: %v", seed, err)
		}
	})
}

// runCutStarts starts a log five times after rounds in flight that land in part, each start cut up to five times at one of its writes.
func runCutStarts(t *testing.T, seed uint64) error {
	r := core.NewRand(sim.Salted(seed))
	cfg := mergeConfig(1)
	cfg.CommitDepth = int(r.Range(1, 3))
	h := slotHarness(t, 256, 40, cfg)
	h.byLog = true
	v := uint32(0)
	next := func() (disklog.Stream, disklog.Item) {
		v++
		return []disklog.Stream{disklog.Hot, disklog.Cold}[r.Below(2)], h.chunkWrite(v, 0, []uint16{1, 5, 60, 200}[r.Below(4)], uint64(v))
	}
	land := func() {
		lands := r.Below(5)
		h.disk.CrashSectors(func(int, core.LBA, int) bool { return r.Chance(lands, 4) })
	}
	for range 5 {
		for range r.Range(1, 4) {
			h.put(next())
			if r.Chance(1, 4) {
				h.checkpointAll()
			}
		}
		for range r.Below(uint64(cfg.CommitDepth) + 1) {
			h.submit(next())
		}
		h.stepWrites()
		land()
		for cuts, cut := 0, true; cut; cuts++ {
			var res *recovered
			left := r.Below(8)
			res, cut = h.recoverOnce(disklog.ModeOpen, func(a core.Action) bool {
				if a.Kind == core.ActDiskRead || cuts == 5 {
					return false
				}
				left--
				return left > 7
			})
			switch {
			case cut:
				land()
			case res.err != nil || len(res.outranked) > 0:
				return fmt.Errorf("%v, %v outranked", res, lsnsOf(res.outranked))
			}
		}
	}
	return nil
}

// A start that writes no record of its own lets such a round come back, or has the disk refused, at some seed.
func TestAStartWithNoRecordOfItsOwnIsCaught(t *testing.T) {
	t.Parallel()
	if !seeds.Catch(t, nil, 11, seeds.For(15, 400), func(seed uint64) (bool, error) {
		return runResume(t, seed, true, nil, disklog.Plants{LSNsGivenAgain: true}, &resumeSeen{}) != nil, nil
	}) {
		t.Error("every seed kept every write, and none came back")
	}
}
