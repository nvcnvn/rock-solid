package disklog_test

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// Review (doubtdurable): as TestTheCleanerLeavesAMarksSegmentUntilACheckpointAfterTheRestart, but
// the log crashes again before any checkpoint: the second restart passes the mark, the store's
// index keys of it are in memory again, and the cleaner must leave the mark's segment until a
// checkpoint since that restart, or a third crash finds no mark.
func TestReviewTheCleanerLeavesAMarksSegmentAfterASecondRestart(t *testing.T) {
	type logged struct {
		h       *harness
		seg     uint32
		version uint64
	}
	hot := func(l *logged) disklog.Event {
		l.version++
		tk := l.h.submit(disklog.Hot, l.h.chunkWrite(uint32(l.version%16), 0, 1, l.version))
		l.h.run()
		return l.h.durableOf(tk)
	}
	start := func() *logged {
		l := &logged{h: formatted(t, 1<<16*core.BlockSize, testConfig(0))}
		first := hot(l).Segment
		for l.seg = first; l.seg == first; l.seg = hot(l).Segment {
		}
		return l
	}
	name := func(l *logged) {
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
	dry := start()
	fits := 1
	for hot(dry).Segment == dry.seg {
		fits++
	}
	l := start()
	for range fits - 2 {
		hot(l)
	}
	name(l)
	doomed := hot(l)
	if doomed.Segment != l.seg {
		t.Fatalf("the last record went to segment %d, not %d", doomed.Segment, l.seg)
	}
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
	hot(l)
	if u, _ := l.h.log.Usage(l.seg); u.Newest > l.h.log.ReplayFloor() || l.h.log.ReplayFloor() == 0 {
		t.Fatalf("segment %d (%+v) is past the replay floor %d: no test of the hold", l.seg, u, l.h.log.ReplayFloor())
	}
	if l.h.log.Cleanable(l.seg) {
		t.Fatalf("segment %d, holding the mark, is cleanable after a second restart with no checkpoint since", l.seg)
	}
}
