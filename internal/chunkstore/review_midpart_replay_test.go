package chunkstore

import (
	"flag"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

var reviewHeld = flag.Int("review.held", 0, "chunks with a held write each, for TestReviewMidpartReplayTime")

// A disk in many PGs restarts past a lost record, with one held write in each of n chunks, and reads one decision marker per PG after
// it. It logs the time replay spends releasing what each marker settles, without noteGaps and with it, and the check at the end.
func TestReviewMidpartReplayTime(t *testing.T) {
	if *reviewHeld == 0 {
		t.Skip("a measurement: -review.held=16384")
	}
	const pgs = 128
	for _, gaps := range []bool{false, true} {
		h := newHarness(t, testConfig())
		for pg := range uint32(pgs) {
			h.sync(h.persist(pg, pgs, 2, nil))
		}
		s := h.s
		fillHeld := func() {
			s.held, s.heldAt, s.lost.after, s.lost.marks = nil, nil, nil, nil
			for i := range uint32(*reviewHeld) {
				w := disklog.WriteEntry(testPool, chunk(i), MakeVersion(2, 1), 8, 1)
				w.Kind = disklog.EntryWriter
				e := disklog.WriteEntry(testPool, chunk(i), MakeVersion(2, 1), 8, 1)
				e.Last = true
				for _, e := range []disklog.Entry{w, e} {
					s.hold(item{entry: e, state: itemDurable, lsn: uint64(i + 1)})
				}
			}
		}
		fillHeld()
		at := time.Now()
		for pg := range uint32(pgs) {
			d := disklog.DecisionEntry(testPool, pg, pgs, 3)
			if gaps {
				s.noteGaps(&d)
			}
			s.releaseHeld(func(it item) bool { return core.PGIndexOf(it.entry.Chunk.Hash(), pgs) == pg })
		}
		markers := time.Since(at)
		if len(s.held) != 0 || len(s.lost.after) != 0 {
			t.Fatalf("%d held and %d doubted after every marker", len(s.held), len(s.lost.after))
		}
		fillHeld()
		at = time.Now()
		if gaps {
			s.noteGaps(nil)
		}
		t.Logf("noteGaps %v: %d chunks held, %d markers %v, at the end %v", gaps, *reviewHeld, pgs, markers, time.Since(at))
	}
}
