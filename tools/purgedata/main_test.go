package main

import (
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

func rec(node uint32, ino uint64, step trace.PurgeStep, a, b, c uint64) trace.Record {
	return trace.Record{Node: node, Name: trace.OutPurge, Fields: [trace.MaxFields]uint64{ino, uint64(step), a, b, c}}
}

func step(ino, session uint64, step trace.FileStep) trace.Record {
	return trace.Record{Name: trace.OutFile, Fields: [trace.MaxFields]uint64{ino, session, uint64(step)}}
}

func lines(t *testing.T, recs ...trace.Record) string {
	t.Helper()
	d, err := data("m", recs)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// A Txn is one line, of the first replica that applies it, with all it left of every file: bytes by the
// rank of their place in a chunk, chunks but for the hole.
func TestATxnIsALineOfWhatTheFirstReplicaToApplyItLeft(t *testing.T) {
	const at = core.ChunkSize
	d := lines(t, rec(0, 0, trace.PurgeBegins, 5, 0, 0),
		rec(1, 0, trace.PurgeTxn, 9, 0, 5), rec(1, 7, trace.PurgeSize, 2*at+100, 1, 0), rec(1, 7, trace.PurgeAlloc, 4, 1, 2),
		rec(1, 7, trace.PurgeEntry, 40, 3, 1), rec(1, 7, trace.PurgeEntryHole, 1, 2, 0),
		rec(2, 0, trace.PurgeTxn, 9, 0, 5), rec(2, 7, trace.PurgeSize, 2*at+100, 1, 0),
		step(7, 5, trace.FileOpening))
	want := `Trace == <<
[k |-> "begin", n |-> "s5"],
[k |-> "txn", f |-> <<[size |-> 8, alloc |-> {0, 2, 3}, linked |-> TRUE, gone |-> FALSE, entry |-> <<1, {0, 2}, TRUE>>]>>],
[k |-> "opening", n |-> "s5", i |-> 1]
>>`
	if !strings.Contains(d, want) || !strings.Contains(d, "TChunkBlocks == 3\nTChunks == 4\n") {
		t.Errorf("no %q in\n%s", want, d)
	}
}

// A session is fenced, and its fence acknowledged, once the owner's own table shows it, a new owner's from
// its start; a file freed in a grace period is named by the line of the owner whose it is.
func TestAFenceIsALineOnceTheOwnersTableShowsIt(t *testing.T) {
	d := lines(t, rec(0, 0, trace.PurgeBegins, 5, 0, 0), rec(1, 0, trace.PurgeOwns, 2, 0, 0), rec(1, 0, trace.PurgeGraceEnds, 2, 0, 0),
		rec(0, 0, trace.PurgeFences, 5, 3, 0), rec(2, 0, trace.PurgeTable, 3, 3, 0), rec(1, 0, trace.PurgeTable, 3, 2, 0),
		rec(2, 0, trace.PurgeOwns, 4, 0, 0), rec(2, 0, trace.PurgeTxn, 8, 0, 0), rec(2, 7, trace.PurgeSize, 0, 0, 0),
		rec(2, 0, trace.PurgeTxn, 9, 0, 0), rec(2, 7, trace.PurgeGone, 0, 0, 0))
	want := `[k |-> "own", late |-> {}],
[k |-> "grace"],
[k |-> "fence", n |-> "s5"],
[k |-> "own", late |-> {1}],
[k |-> "ack", n |-> "s5"],
[k |-> "txn"`
	if !strings.Contains(d, want) {
		t.Errorf("no %q in\n%s", want, d)
	}
}

func TestATraceTheToolCannotReadStops(t *testing.T) {
	begins := rec(0, 0, trace.PurgeBegins, 5, 0, 0)
	for name, recs := range map[string][]trace.Record{
		"another record": {begins, {Name: trace.OutTable}},
		"no file":        {begins},
		"an older term":  {begins, step(7, 5, trace.FileOpening), rec(1, 0, trace.PurgeOwns, 2, 0, 0), rec(1, 0, trace.PurgeOwns, 2, 0, 0)},
		"a file back":    {begins, rec(1, 0, trace.PurgeTxn, 8, 0, 0), rec(1, 7, trace.PurgeSize, 0, 0, 0), rec(1, 7, trace.PurgeGone, 0, 0, 0), rec(1, 7, trace.PurgeSize, 0, 1, 0)},
		"a file's step":  {begins, step(7, 5, trace.FileFlushed)},
	} {
		if d, err := data("m", recs); err == nil {
			t.Errorf("%s: gives a module\n%s", name, d)
		}
	}
}
