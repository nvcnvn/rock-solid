package main

import (
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/trace"
)

// A direct call goes out as several WRITEs at once: when the later one fails and then the earlier one lands, the
// trace has a line for each, and the landed one is the one that landed.
func TestReviewAWriteThatFailsBesideAnotherIsNotTakenForIt(t *testing.T) {
	at := func(s trace.FileStep, off, end uint64) trace.Record {
		r := step(4, 7, s)
		r.Fields[3], r.Fields[4] = end, off<<1
		return r
	}
	got := lines(t, rec(1, 4, trace.PurgeSize, 0, 1, 0), step(4, 7, trace.FileOpening), step(4, 7, trace.FileOpened),
		at(trace.FileSent, 0, 4096), at(trace.FileSent, 4096, 8192), at(trace.FileUnwritten, 4096, 8192), at(trace.FileWrote, 0, 4096))
	if strings.Count(got, `"stored"`) != 2 || strings.Count(got, "ok |-> FALSE") != 1 {
		t.Errorf("lines:\n%s", got)
	}
}
