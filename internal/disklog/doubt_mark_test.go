package disklog_test

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

func doubtedVersions(res *recovered) []uint64 {
	var vs []uint64
	for _, e := range res.doubted {
		vs = append(vs, e.Version)
	}
	slices.Sort(vs)
	return slices.Compact(vs)
}

// A record replay drops in doubt is marked so in place, and every later restart reports its write
// in doubt again, before and after the log writes past it, rather than finding a blank there.
func TestARecordDroppedInDoubtIsInDoubtAtEveryLaterRestart(t *testing.T) {
	h := rotLog(t)
	h.disk.StickyBad(22, 22, sim.FailIO)
	h.crashLanding()
	for range 2 {
		res := h.reopen()
		h.wantLSNs(res, lsnRange(1, 4))
		if got := doubtedVersions(res); !slices.Equal(got, []uint64{5}) {
			t.Fatalf("doubted versions %v, want [5]", got)
		}
		h.crashLanding()
	}
	h.reopen()
	h.put(disklog.Hot, h.chunkWrite(9, 0, 1, 9))
	res := h.reopen()
	h.wantLSNs(res, lsnRange(1, 5))
	if got := doubtedVersions(res); !slices.Equal(got, []uint64{5}) {
		t.Fatalf("after a write past the mark: doubted versions %v, want [5]", got)
	}
}

// Recovery marks records 3, 4 and 5 in doubt (3 torn, 4 and 5 after it) and crashes with only 3's
// mark landed: the next replay passes that mark and drops 4 and 5 as following it, in doubt still.
func TestARecordAfterAMarkInDoubtIsInDoubt(t *testing.T) {
	cfg := testConfig(0)
	cfg.CommitDepth = 3
	h := formatted(t, gib, cfg)
	h.twoBlockWrites(2)
	for i := 2; i < 5; i++ {
		h.submit(disklog.Hot, h.chunkWrite(uint32(i), 0, 2, uint64(i+1)))
	}
	h.stepWrites()
	h.crashLanding(71, 72, 74, 75, 76, 77, 78, 79)
	crashed := false
	res := h.recoverCrashing(disklog.ModeOpen, func(a core.Action) bool {
		if crashed || a.Kind != core.ActDiskFsync {
			return false
		}
		crashed = true
		h.crashLanding(71)
		return true
	})
	if !crashed {
		t.Fatal("recovery issued no flush after its marks")
	}
	if res.err != nil {
		t.Fatal(res.err)
	}
	h.wantLSNs(res, lsnRange(1, 2))
	if got := doubtedVersions(res); !slices.Equal(got, []uint64{3, 4, 5}) {
		t.Fatalf("doubted versions %v, want [3 4 5]", got)
	}
}

// With DoubtInMemory (epoch's neg-doubt-in-memory), recovery erases the record it drops in doubt,
// and the next restart reports nothing in doubt: the second crash forgets the version.
func TestDoubtInMemoryForgetsTheVersionAtASecondCrash(t *testing.T) {
	h := rotLog(t)
	h.cfg.Plants.DoubtInMemory = true
	h.disk.StickyBad(22, 22, sim.DamageRead)
	h.crashLanding()
	if got := doubtedVersions(h.reopen()); !slices.Equal(got, []uint64{5}) {
		t.Fatalf("first restart: doubted versions %v, want [5]", got)
	}
	h.crashLanding()
	if got := doubtedVersions(h.reopen()); len(got) != 0 {
		t.Fatalf("second restart: doubted versions %v, want none with the plant", got)
	}
}

// segLog is a log on a disk of 2^16 blocks that writes one-block chunk writes to its hot stream,
// and seg a hot segment it filled.
type segLog struct {
	h       *harness
	seg     uint32
	version uint64
}

// hot logs the next hot write and returns its durable event.
func (l *segLog) hot() disklog.Event {
	l.version++
	tk := l.h.submit(disklog.Hot, l.h.chunkWrite(uint32(l.version%16), 0, 1, l.version))
	l.h.run()
	return l.h.durableOf(tk)
}

// name names a checkpoint in a segment header by rolling the cold stream over.
func (l *segLog) name() {
	l.h.checkpointPieces(nil, 1, 100)
	from := uint32(0)
	for i := uint64(1); ; i++ {
		tk := l.h.submit(disklog.Cold, l.h.chunkWrite(100, 0, 1, i))
		l.h.run()
		s := l.h.durableOf(tk).Segment
		if from != 0 && s != from {
			return
		}
		from = s
	}
}

// lastOfASegment logs hot writes until the next would be the last of hot segment seg, names a
// checkpoint, and logs that last write: the checkpoint's replay floor passes every other record of
// seg and not that one.
func lastOfASegment(t *testing.T) (*segLog, disklog.Event) {
	t.Helper()
	return lastOfASegmentWith(t, (*segLog).hot)
}

// lastOfASegmentWith is lastOfASegment with last logging the segment's last record.
func lastOfASegmentWith(t *testing.T, last func(*segLog) disklog.Event) (*segLog, disklog.Event) {
	t.Helper()
	start := func() *segLog {
		l := &segLog{h: formatted(t, 1<<16*core.BlockSize, testConfig(0))}
		first := l.hot().Segment
		for l.seg = first; l.seg == first; l.seg = l.hot().Segment {
		}
		return l
	}
	dry := start()
	fits := 1
	for dry.hot().Segment == dry.seg {
		fits++
	}
	l := start()
	for range fits - 2 {
		l.hot()
	}
	l.name()
	ev := last(l)
	if ev.Segment != l.seg {
		t.Fatalf("the last record went to segment %d, not %d", ev.Segment, l.seg)
	}
	return l, ev
}

// A segment whose last record recovery marks in doubt is left by the cleaner, though a manifest
// named before the crash passes every record it keeps, until a checkpoint taken since the restart
// is the oldest a restart may load: a restart before then must find the mark.
func TestTheCleanerLeavesAMarksSegmentUntilACheckpointAfterTheRestart(t *testing.T) {
	l, doomed := lastOfASegment(t)
	l.h.cfg = older(l.h.cfg) // A start's first record would fit behind the mark, and keep the segment past the replay floor.
	data := doomed.LBA + core.LBA(doomed.HeaderBlocks)
	l.h.disk.StickyBad(data, data, sim.FailIO)
	l.h.crashLanding()
	if got := doubtedVersions(l.h.reopen()); !slices.Equal(got, []uint64{l.version}) {
		t.Fatalf("doubted versions %v, want [%d]", got, l.version)
	}
	if l.hot().Segment == l.seg {
		t.Fatal("the next record still went to the mark's segment")
	}
	if u, _ := l.h.log.Usage(l.seg); u.Newest > l.h.log.ReplayFloor() || l.h.log.ReplayFloor() == 0 {
		t.Fatalf("segment %d (%+v) is past the replay floor %d: no test of the hold", l.seg, u, l.h.log.ReplayFloor())
	}
	if l.h.log.Cleanable(l.seg) {
		t.Fatalf("segment %d, holding the mark, is cleanable before a checkpoint since the restart", l.seg)
	}
	for i := 0; !l.h.log.Cleanable(l.seg); i++ {
		if i == 3 {
			t.Fatalf("segment %d is held past %d checkpoints since the restart (replay floor %d)", l.seg, i, l.h.log.ReplayFloor())
		}
		l.name()
	}
}

// As TestTheCleanerLeavesAMarksSegmentUntilACheckpointAfterTheRestart, but
// the log crashes again before any checkpoint: the second restart passes the mark, the store's
// index keys of it are in memory again, and the cleaner must leave the mark's segment until a
// checkpoint since that restart, or a third crash finds no mark.
func TestTheCleanerLeavesAMarksSegmentAfterASecondRestart(t *testing.T) {
	l, doomed := lastOfASegment(t)
	l.h.cfg = older(l.h.cfg) // A start's first record would fit behind the mark, and keep the segment past the replay floor.
	data := doomed.LBA + core.LBA(doomed.HeaderBlocks)
	l.h.disk.StickyBad(data, data, sim.FailIO)
	want := []uint64{l.version}
	l.h.crashLanding()
	if got := doubtedVersions(l.h.reopen()); !slices.Equal(got, want) {
		t.Fatalf("first restart: doubted versions %v, want %v", got, want)
	}
	l.h.crashLanding()
	if got := doubtedVersions(l.h.reopen()); !slices.Equal(got, want) {
		t.Fatalf("second restart: doubted versions %v, want %v", got, want)
	}
	l.hot()
	if u, _ := l.h.log.Usage(l.seg); u.Newest > l.h.log.ReplayFloor() || l.h.log.ReplayFloor() == 0 {
		t.Fatalf("segment %d (%+v) is past the replay floor %d: no test of the hold", l.seg, u, l.h.log.ReplayFloor())
	}
	if l.h.log.Cleanable(l.seg) {
		t.Fatalf("segment %d, holding the mark, is cleanable after a second restart with no checkpoint since", l.seg)
	}
}

// A segment whose last record a restart finds lost (its header unreadable, records after it
// durable) is left by the cleaner, though a manifest named before the crash passes every record
// it keeps, until a checkpoint taken since the restart is the oldest a restart may load. Reused
// before then, the next replay finds no hole where the record was, and fails the open.
func TestTheCleanerLeavesALostRecordsSegmentUntilACheckpointAfterTheRestart(t *testing.T) {
	l, lost := lastOfASegment(t)
	for range 4 {
		l.hot()
	}
	rotHeader(l.h, lost.LBA)
	l.h.crashLanding()
	if res := l.h.reopen(); res.lost != lost.LSN {
		t.Fatalf("first restart: lost %d, want %d", res.lost, lost.LSN)
	}
	u, _ := l.h.log.Usage(l.seg)
	if u.Newest > l.h.log.ReplayFloor() || l.h.log.ReplayFloor() == 0 {
		t.Fatalf("segment %d (%+v) is past the replay floor %d: no test of the hold", l.seg, u, l.h.log.ReplayFloor())
	}
	if l.h.log.Cleanable(l.seg) {
		if err := l.h.log.AddLive(l.seg, -int(u.Live)); err != nil {
			t.Fatal(err)
		}
		if err := l.h.log.Free(&l.h.ctx, l.seg, &l.h.out); err != nil {
			t.Fatal(err)
		}
		l.h.run()
		for i := 0; l.hot().Segment != l.seg; i++ {
			if i == 5000 {
				t.Fatalf("segment %d, holding the lost record, is cleanable before a checkpoint since the restart", l.seg)
			}
		}
		l.h.crashLanding()
		res := l.h.recover(disklog.ModeOpen)
		t.Fatalf("segment %d, holding the lost record, was cleaned and reused before a checkpoint since the restart; the next open: %v, lost %d", l.seg, res.err, res.lost)
	}
	l.h.crashLanding()
	if res := l.h.reopen(); res.lost != lost.LSN {
		t.Fatalf("second restart: lost %d, want %d", res.lost, lost.LSN)
	}
	for i := 0; !l.h.log.Cleanable(l.seg); i++ {
		if i == 3 {
			t.Fatalf("segment %d is held past %d checkpoints since the restart (replay floor %d)", l.seg, i, l.h.log.ReplayFloor())
		}
		l.name()
	}
}
