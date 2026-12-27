package main

import (
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

func rec(session uint64, step trace.FileStep, v, w uint64) trace.Record {
	return trace.Record{Name: trace.OutFile, Fields: [trace.MaxFields]uint64{9, session, uint64(step), v, w}}
}

// A write leaves the size at its end, a truncate names both sizes it compares, and a fence ends
// the session's lease first; a session with no step on the file is no node.
func TestAModuleNamesTheRunsSizesByRank(t *testing.T) {
	fence := rec(7, trace.FileFenced, 0, 0)
	fence.Fields[0] = 0
	other := rec(3, trace.FileFenced, 0, 0)
	other.Fields[0] = 0
	m, err := module("m", []trace.Record{rec(7, trace.FileWrote, 8192, 4096<<1|1), other, rec(8, trace.FileTruncate, 4096, 8192), rec(7, trace.FileRefused, uint64(trace.FileFree), 0), fence})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`TNodes == {"s7", "s8"}`, "TRegions == 0 .. 2\n", "TMaxLapses == 1\n",
		`[k |-> "wrote", n |-> "s7", v |-> 3, waits |-> FALSE, dirty |-> TRUE],
[k |-> "truncate", n |-> "s8", v |-> 2, was |-> 3, dirty |-> TRUE],
[k |-> "refused", n |-> "s7", of |-> "free", known |-> TRUE, dirty |-> FALSE],
[k |-> "lapsed", n |-> "s7", dirty |-> TRUE],
[k |-> "fenced", n |-> "s7", dirty |-> TRUE]`,
	} {
		if !strings.Contains(m, want) {
			t.Errorf("no %q in\n%s", want, m)
		}
	}
}

// A write is one of each region it covers, those that another write's end cut out of it too.
func TestAWriteOverAShorterOnesEndIsOneOfEachRegion(t *testing.T) {
	m, err := module("m", []trace.Record{rec(7, trace.FileWrote, 100, 1), rec(8, trace.FileSent, 300, 0), rec(8, trace.FileWrote, 300, 1), rec(8, trace.FileWrote, 400, 300<<1|1)})
	want := `[k |-> "wrote", n |-> "s7", v |-> 2, waits |-> FALSE, dirty |-> TRUE],
[k |-> "sent", n |-> "s8", v |-> 2, dirty |-> TRUE],
[k |-> "sent", n |-> "s8", v |-> 3, dirty |-> TRUE],
[k |-> "wrote", n |-> "s8", v |-> 2, waits |-> FALSE, dirty |-> TRUE],
[k |-> "wrote", n |-> "s8", v |-> 3, waits |-> FALSE, dirty |-> TRUE],
[k |-> "wrote", n |-> "s8", v |-> 4, waits |-> FALSE, dirty |-> TRUE]
`
	if err != nil || !strings.Contains(m, want) {
		t.Errorf("%v\n%s", err, m)
	}
}

// The write of a WRITE that waits for the sync recorded right after it says so, and that sync that it is a WRITE's; one before a FLUSH or FSYNC of
// another request, or beside another node's, does not.
func TestAWriteThatSyncsWaitsForItsCommit(t *testing.T) {
	m, err := module("m", []trace.Record{rec(7, trace.FileWrote, 100, 1), rec(7, trace.FileSync, 40, 1), rec(7, trace.FileWrote, 100, 1), rec(8, trace.FileSync, 42, 3), rec(7, trace.FileWrote, 100, 1), rec(7, trace.FileSync, 44, 3), rec(7, trace.FileSync, 46, 2)})
	want := `[k |-> "wrote", n |-> "s7", v |-> 2, waits |-> FALSE, dirty |-> TRUE],
[k |-> "sync", n |-> "s7", id |-> 1, write |-> FALSE, dirty |-> TRUE],
[k |-> "wrote", n |-> "s7", v |-> 2, waits |-> FALSE, dirty |-> TRUE],
[k |-> "sync", n |-> "s8", id |-> 2, write |-> TRUE, dirty |-> TRUE],
[k |-> "wrote", n |-> "s7", v |-> 2, waits |-> TRUE, dirty |-> TRUE],
[k |-> "sync", n |-> "s7", id |-> 3, write |-> TRUE, dirty |-> TRUE],
[k |-> "sync", n |-> "s7", id |-> 4, write |-> TRUE, dirty |-> FALSE]
`
	if err != nil || !strings.Contains(m, want) {
		t.Errorf("%v\n%s", err, m)
	}
}

// An answer to a drain says whether a settle asked for it, which cuts no write, or a truncate.
func TestADrainNamesASettlesAsk(t *testing.T) {
	m, err := module("m", []trace.Record{rec(7, trace.FileDrain, 1, 1), rec(7, trace.FileDrained, 100, 0), rec(7, trace.FileDrain, 2, 3), rec(7, trace.FileDrained, 100, 1)})
	want := `[k |-> "drain", n |-> "s7", settle |-> FALSE, dirty |-> TRUE],
[k |-> "drained", n |-> "s7", v |-> 2, cut |-> FALSE, dirty |-> TRUE],
[k |-> "drain", n |-> "s7", settle |-> TRUE, dirty |-> TRUE],
[k |-> "drained", n |-> "s7", v |-> 2, cut |-> TRUE, dirty |-> TRUE]
`
	if err != nil || !strings.Contains(m, want) {
		t.Errorf("%v\n%s", err, m)
	}
}

// An attribute answer is recorded only from a mount whose lease ran out, so its line follows that end.
func TestAnAnswerInALapseFollowsTheLeasesEnd(t *testing.T) {
	m, err := module("m", []trace.Record{rec(7, trace.FileWrote, 8192, 1), rec(7, trace.FileShown, 0, 0)})
	if want := `[k |-> "lapsed", n |-> "s7", dirty |-> TRUE],
[k |-> "shown", n |-> "s7", dirty |-> TRUE]`; err != nil || !strings.Contains(m, want) || !strings.Contains(m, "TMaxLapses == 1\n") {
		t.Errorf("%v, no %q in\n%s", err, want, m)
	}
}

func TestALockTheSpecDoesNotHaveCutsTheTrace(t *testing.T) {
	for name, r := range map[string]trace.Record{
		"a shared lock":  rec(7, trace.FileLocked, uint64(meta.LockShared), 0),
		"a flock":        rec(7, trace.FileLocked, uint64(meta.LockExclusive|meta.LockFlock), 0),
		"a changed mode": rec(7, trace.FileRekeyed, uint64(meta.LockExclusive), 0),
	} {
		m, err := module("m", []trace.Record{rec(7, trace.FileSynced, 0, 0), r, rec(7, trace.FileLost, 0, 0)})
		if err != nil || !strings.Contains(m, `"synced"`) || strings.Contains(m, `"lost"`) || !strings.Contains(m, "Cut at record 2 of 3") {
			t.Errorf("%s: %v\n%s", name, err, m)
		}
	}
}

func TestAFailedDirectWritesUndoingCutsTheTrace(t *testing.T) {
	m, err := module("m", []trace.Record{rec(7, trace.FileWrote, 8192, 1), rec(7, trace.FileUndone, 4096, 1), rec(7, trace.FileCommit, 4096, 4096)})
	if err != nil || !strings.Contains(m, `"wrote"`) || strings.Contains(m, `"commit"`) || !strings.Contains(m, "Cut at record 2 of 3") {
		t.Errorf("%v\n%s", err, m)
	}
}

func TestASyncOfAFreedFileCutsTheTrace(t *testing.T) {
	m, err := module("m", []trace.Record{rec(7, trace.FileSync, 40, 1), rec(7, trace.FileGone, 0, 1), rec(7, trace.FileSynced, 40, 0)})
	if err != nil || !strings.Contains(m, `"sync"`) || strings.Contains(m, `"synced"`) || !strings.Contains(m, "Cut at record 2 of 3") {
		t.Errorf("%v\n%s", err, m)
	}
}

func TestAStepWithNoSpecActionStops(t *testing.T) {
	two := []trace.Record{rec(7, trace.FileSynced, 0, 0), rec(7, trace.FileSynced, 0, 0)}
	two[1].Fields[0] = 10
	for name, recs := range map[string][]trace.Record{
		"a shared lock":   {rec(7, trace.FileLocked, uint64(meta.LockShared), 0)},
		"a flock":         {rec(7, trace.FileLocked, uint64(meta.LockExclusive|meta.LockFlock), 0)},
		"a changed mode":  {rec(7, trace.FileRekeyed, uint64(meta.LockExclusive), 0)},
		"another record":  {{Name: trace.OutTable}},
		"two files":       two,
		"no step at all":  nil,
		"an unknown step": {rec(7, 99, 0, 0)},
	} {
		if m, err := module("m", recs); err == nil {
			t.Errorf("%s: gives a module\n%s", name, m)
		}
	}
}

// A FLUSH or FSYNC and its answer share a number.
func TestASyncsAnswerNamesItsArrival(t *testing.T) {
	m, err := module("m", []trace.Record{rec(7, trace.FileSync, 90, 1), rec(7, trace.FileSync, 40, 1), rec(7, trace.FileUnsynced, 40, 1), rec(7, trace.FileSynced, 90, 0)})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"sync", n |-> "s7", id |-> 1,`, `"sync", n |-> "s7", id |-> 2,`,
		`"unsynced", n |-> "s7", id |-> 2,`, `"synced", n |-> "s7", id |-> 1,`,
	} {
		if !strings.Contains(m, want) {
			t.Errorf("no %q in\n%s", want, m)
		}
	}
}

// Every step has a line but a change of the key's mode, a resend and an undoing, which the spec does not have.
func TestEveryStepButARekeyHasAKind(t *testing.T) {
	for s := trace.FileOpening; s <= trace.FileGapSettled; s++ {
		if _, ok := kinds[s]; ok == (s == trace.FileRekeyed || s == trace.FileResends || s == trace.FileUndone) {
			t.Errorf("step %d: has a kind: %v", s, ok)
		}
	}
}

// A session whose opens had no answer, and that did nothing else before its fence, is no node, unless the trace holds no other.
func TestASessionThatOnlySentOpensIsLeftOut(t *testing.T) {
	alone := []trace.Record{rec(7, trace.FileOpening, 0, 0), rec(7, trace.FileFenced, 0, 0)}
	m, err := module("m", append(alone[:2:2], rec(8, trace.FileOpening, 0, 0), rec(8, trace.FileOpened, 0, 0), rec(9, trace.FileOpening, 0, 0), rec(9, trace.FileWrote, 100, 1)))
	if err != nil || !strings.Contains(m, `TNodes == {"s8", "s9"}`) || strings.Contains(m, `"s7"`) {
		t.Errorf("%v\n%s", err, m)
	}
	if m, err = module("m", alone); err != nil || !strings.Contains(m, `TNodes == {"s7"}`) {
		t.Errorf("%v\n%s", err, m)
	}
}
