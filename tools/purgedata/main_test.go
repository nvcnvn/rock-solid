package main

import (
	"slices"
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
		rec(1, 7, trace.PurgeEntry, 40, 3, 0), rec(1, 7, trace.PurgeEntryHole, 1, 2, 0),
		rec(2, 0, trace.PurgeTxn, 9, 0, 5), rec(2, 7, trace.PurgeSize, 2*at+100, 1, 0),
		step(7, 5, trace.FileOpening))
	want := `Trace == <<
[k |-> "begin", n |-> "s5"],
[k |-> "txn", n |-> "s5", f |-> <<[size |-> 8, alloc |-> {0, 2, 3}, linked |-> TRUE, gone |-> FALSE, entry |-> <<1, {0, 2}, FALSE>>]>>, b |-> 6, up |-> FALSE, by |-> {}],
[k |-> "opening", n |-> "s5", i |-> 1]
>>`
	if !strings.Contains(d, want) || !strings.Contains(d, "TChunkBlocks == 3\nTChunks == 4\n") {
		t.Errorf("no %q in\n%s", want, d)
	}
}

// A session is fenced, and its fence acknowledged, once the owner's own table shows it, a new owner's from
// its start; a file freed in a grace period by an earlier owner's Txn is named by the line of the newest.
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
[k |-> "txn", n |-> ""`
	if !strings.Contains(d, want) {
		t.Errorf("no %q in\n%s", want, d)
	}
	d = lines(t, rec(0, 0, trace.PurgeBegins, 5, 0, 0), rec(2, 0, trace.PurgeOwns, 4, 0, 0), rec(2, 0, trace.PurgeTxn, 8, 3<<32, 0), rec(2, 7, trace.PurgeSize, 0, 0, 0),
		rec(2, 0, trace.PurgeTxn, 9, 4<<32, 0), rec(2, 7, trace.PurgeGone, 0, 0, 0))
	if want := `[k |-> "own", late |-> {}]`; !strings.Contains(d, want) {
		t.Errorf("no %q for a file the owner itself freed in\n%s", want, d)
	}
}

// The purge run's records: a run of entries is one line, before the punches of it; a raise names the byte of the
// write it was for; a landing is that of the punch with its place, whatever node sent it, and one refused has none.
func TestAPurgeIsALineOfItsRunAndOneForEachPunchThatLands(t *testing.T) {
	const at = core.ChunkSize
	punch := func(offset, incarnation uint64) (uint64, uint64) { return 1<<32 | offset, incarnation }
	p, term := punch(50, 2)
	d := lines(t, rec(1, 0, trace.PurgeOwns, 2, 0, 0),
		rec(1, 0, trace.PurgeTxn, 8, 0, 2), rec(1, 7, trace.PurgeSize, 0, 1, 0), rec(1, 7, trace.PurgeAlloc, 2, 0, 0),
		rec(0, 7, trace.PurgeWrote, at+100, 0, 0),
		rec(1, 0, trace.PurgeTxn, 9, 0, 2), rec(1, 7, trace.PurgeSize, at+50, 1, 0), rec(1, 7, trace.PurgeEntry, at+50, 2, 0),
		rec(1, 7, trace.PurgeRun, 0, 0, at+50),
		rec(1, 7, trace.PurgePunch, p, 1, term), rec(0, 7, trace.PurgeLanded, p, term, 0),
		rec(1, 7, trace.PurgePunch, p, 2, term), rec(0, 7, trace.PurgeLanded, p, term, 2), rec(1, 0, trace.PurgePunched, 2, 1, 0),
		rec(0, 7, trace.PurgeFresh, 1, 0, 0))
	for _, want := range []string{`, b |-> 4, up |-> FALSE, by |-> {}],
[k |-> "wrote", i |-> 1, b |-> 4],
`, `[k |-> "scan", run |-> {1}, start |-> <<4>>],
[k |-> "punch", i |-> 1, c |-> 1, lo |-> 4, t |-> 1, own |-> TRUE, fl |-> {}],
[k |-> "punch", i |-> 1, c |-> 1, lo |-> 4, t |-> 2, own |-> TRUE, fl |-> {}],
[k |-> "land", t |-> 2],
[k |-> "fresh", i |-> 1, c |-> 1]
`, "TWriters == <<\"w1\">>\n"} {
		if !strings.Contains(d, want) {
			t.Errorf("no %q in\n%s", want, d)
		}
	}
}

// A server that restarts numbers its punches anew: an answer is for the last punch of its number. A node with
// another term's purger sends no punch of its own.
func TestAPunchAnswerIsForTheLastPunchOfItsNumber(t *testing.T) {
	d := lines(t, rec(1, 0, trace.PurgeOwns, 2, 0, 0), rec(1, 7, trace.PurgePunch, 0, 1, 2),
		rec(2, 0, trace.PurgeOwns, 3, 0, 0), rec(1, 7, trace.PurgePunch, 0, 1, 2), rec(1, 0, trace.PurgePunched, 1, 1, 0))
	for _, want := range []string{`t |-> 1, own |-> TRUE`, `t |-> 2, own |-> FALSE, fl |-> {}],
[k |-> "land", t |-> 2]`} {
		if !strings.Contains(d, want) {
			t.Errorf("no %q in\n%s", want, d)
		}
	}
}

// Where only its answer is recorded, an older purger's punch landed before a newer one's on the same chunk, as the
// store takes none after it, though the answer comes last; an answer for a number used anew says nothing of it.
func TestAnOlderPurgersPunchLandsBeforeANewerOnes(t *testing.T) {
	recs := []trace.Record{rec(1, 0, trace.PurgeOwns, 2, 0, 0), rec(1, 7, trace.PurgePunch, 0, 1, 2),
		rec(2, 0, trace.PurgeOwns, 3, 0, 0), rec(2, 7, trace.PurgePunch, 0, 1, 3), rec(2, 0, trace.PurgePunched, 1, 1, 0)}
	last := rec(1, 0, trace.PurgePunched, 1, 1, 0)
	older, newer := `[k |-> "land", t |-> 1]`, `[k |-> "land", t |-> 2]`
	if d, want := lines(t, append(recs, last)...), older+",\n"+newer; !strings.Contains(d, want) {
		t.Errorf("no %q in\n%s", want, d)
	}
	if d := lines(t, append(recs, rec(1, 7, trace.PurgePunch, 0, 1, 2), last)...); strings.Contains(d, older) {
		t.Errorf("%q in\n%s", older, d)
	}
}

// A client's write of a chunk the allocation holds is a line of its own, before the Txn whose purge entry its node had
// not seen; one of a chunk its Txn raised has none, as the Txn names its byte. Each has a line where its bytes land.
// The owner's asks, the client's answers, the owner's count of them and the replies the client hears have one each.
func TestAClientsWritesAndDrainsAreLines(t *testing.T) {
	const at = core.ChunkSize
	file := func(s trace.FileStep, b uint64) trace.Record {
		r := step(7, 5, s)
		r.Fields[3] = b
		return r
	}
	d := lines(t, rec(0, 0, trace.PurgeBegins, 5, 0, 0),
		rec(1, 0, trace.PurgeTxn, 8, 0, 5), rec(1, 7, trace.PurgeSize, 0, 1, 0), rec(1, 7, trace.PurgeAlloc, 2, 0, 0),
		file(trace.FileSent, at+100), file(trace.FileWrote, at+100),
		rec(1, 0, trace.PurgeTxn, 9, 0, 0), rec(1, 7, trace.PurgeSize, 0, 1, 0), rec(1, 7, trace.PurgeEntry, 0, 2, 0),
		file(trace.FileSent, 100), rec(1, 7, trace.PurgeDrain, 1, 1, 0), file(trace.FileWrote, 100),
		file(trace.FileDrain, 1<<32), file(trace.FileDrain, 2<<32), rec(1, 7, trace.PurgeCounted, 5, 1, at+100), file(trace.FileRefused, uint64(trace.FileDrain)), file(trace.FileDrained, 0))
	want := `, b |-> 2, up |-> FALSE, by |-> {}],
[k |-> "stored", n |-> "s5", i |-> 1, b |-> 2, ok |-> TRUE],
[k |-> "sent", n |-> "s5", i |-> 1, b |-> 0],
[k |-> "txn", n |-> "", `
	rest := `[k |-> "drain", i |-> 1, waits |-> 1],
[k |-> "stored", n |-> "s5", i |-> 1, b |-> 0, ok |-> TRUE],
[k |-> "answer", n |-> "s5", i |-> 1, now |-> TRUE],
[k |-> "answer", n |-> "s5", i |-> 1, now |-> FALSE],
[k |-> "counted", n |-> "s5", i |-> 1, mark |-> 3],
[k |-> "heard", n |-> "s5", i |-> 1]
>>`
	if !strings.Contains(d, want) || !strings.Contains(d, rest) {
		t.Errorf("no %q, or no %q in\n%s", want, rest, d)
	}
}

// A direct call goes out as several WRITEs at once: when the later one fails and then the earlier one lands, the
// trace has a line for each, and the landed one is the one that landed.
func TestAWriteThatFailsBesideAnotherIsNotTakenForIt(t *testing.T) {
	d := lines(t, rec(0, 4, trace.PurgeSize, 0, 1, 0), step(4, 7, trace.FileOpening), step(4, 7, trace.FileOpened),
		writeStep(trace.FileSent, 0, 4096), writeStep(trace.FileSent, 4096, 8192), writeStep(trace.FileUnwritten, 4096, 8192), writeStep(trace.FileWrote, 0, 4096))
	want := `[k |-> "stored", n |-> "s7", i |-> 1, b |-> 1, ok |-> FALSE],
[k |-> "stored", n |-> "s7", i |-> 1, b |-> 0, ok |-> TRUE]`
	if !strings.Contains(d, want) {
		t.Errorf("no %q in\n%s", want, d)
	}
}

// Nor does the failure beside it make the landed one a write that never ended, whose byte a later settle names: it keeps its
// own last byte, whichever of the two ended first.
func TestAWriteThatLandsBesideAFailedOneKeepsItsByteAtALaterSettle(t *testing.T) {
	settles := step(4, 9, trace.FileSettles)
	settles.Fields[3], settles.Fields[4] = 8192, 100<<1|1
	for _, first := range []trace.FileStep{trace.FileUnwritten, trace.FileWrote} {
		d := lines(t, rec(0, 4, trace.PurgeSize, 0, 1, 0), step(4, 7, trace.FileOpening), step(4, 7, trace.FileOpened),
			writeStep(trace.FileSent, 0, 4096), writeStep(trace.FileSent, 4096, 8192), writeStep(first, 4096, 8192), writeStep(trace.FileWrote, 0, 4096), settles)
		if want := `[k |-> "sent", n |-> "s7", i |-> 1, b |-> 1]`; !strings.Contains(d, want) {
			t.Errorf("the write beside it ended by step %d: no %q in\n%s", first, want, d)
		}
	}
}

// A write over two chunks whose last one the write beside it raised is two of the spec's: the Txn of its own raise names
// its last byte in the first chunk, and both have a line where it is sent or lands, and where it fails.
func TestAWriteThroughAChunkItRaisedIsOneThereToo(t *testing.T) {
	const c = core.ChunkSize
	raise := func(i, end, hole, holeEnd uint64) []trace.Record {
		return []trace.Record{rec(1, 0, trace.PurgeTxn, i, 0, 7), rec(1, 4, trace.PurgeSize, 0, 1, 0), rec(1, 4, trace.PurgeAlloc, end, hole, holeEnd)}
	}
	for _, ends := range []trace.FileStep{trace.FileWrote, trace.FileUnwritten} {
		recs := []trace.Record{rec(0, 0, trace.PurgeBegins, 7, 0, 0), rec(1, 0, trace.PurgeOwns, 2, 0, 0), step(4, 7, trace.FileOpening), step(4, 7, trace.FileOpened)}
		recs = append(append(recs, raise(1, 3, 1, 2)...), writeStep(trace.FileSent, 2*c+100, 2*c+200))
		recs = append(append(recs, raise(2, 3, 0, 0)...), writeStep(trace.FileSent, 2*c-100, 2*c+100), writeStep(ends, 2*c-100, 2*c+100))
		d, ok := lines(t, recs...), boolTLA(ends == trace.FileWrote)
		for _, want := range []string{`alloc |-> {0, 1, 2}, linked |-> TRUE, gone |-> FALSE, entry |-> None]>>, b |-> 5,`,
			`[k |-> "sent", n |-> "s7", i |-> 1, b |-> 6],
[k |-> "stored", n |-> "s7", i |-> 1, b |-> 5, ok |-> ` + ok + `],
[k |-> "stored", n |-> "s7", i |-> 1, b |-> 6, ok |-> ` + ok + `]`} {
			if !strings.Contains(d, want) {
				t.Errorf("no %q in\n%s", want, d)
			}
		}
	}
}

func writeStep(s trace.FileStep, off, end uint64) trace.Record {
	r := step(4, 7, s)
	r.Fields[3], r.Fields[4] = end, off<<1
	return r
}

// A write whose open was answered with the attributes from before a Txn's purge entry goes before that Txn, and so does
// the answer, though the client took it later.
func TestAWriteOfAnOpenAnsweredBeforeAPurgeEntryFollowsItsAnswer(t *testing.T) {
	sent := step(7, 5, trace.FileSent)
	sent.Fields[3] = 100
	d := lines(t, rec(0, 0, trace.PurgeBegins, 5, 0, 0),
		rec(1, 0, trace.PurgeTxn, 8, 0, 0), rec(1, 7, trace.PurgeSize, 0, 1, 0), rec(1, 7, trace.PurgeAlloc, 2, 0, 0),
		rec(1, 0, trace.PurgeTxn, 9, 0, 0), rec(1, 7, trace.PurgeSize, 0, 1, 0), rec(1, 7, trace.PurgeEntry, 0, 2, 0),
		step(7, 5, trace.FileOpened), sent)
	if want := `[k |-> "opened", n |-> "s5", i |-> 1],
[k |-> "sent", n |-> "s5", i |-> 1, b |-> 0],
[k |-> "txn", n |-> "", `; !strings.Contains(d, want) {
		t.Errorf("no %q in\n%s", want, d)
	}
}

// A file that a client has open twice is released with its last handle.
func TestAFileIsReleasedWithItsLastHandle(t *testing.T) {
	d := lines(t, rec(0, 0, trace.PurgeBegins, 5, 0, 0), step(7, 5, trace.FileOpened), step(7, 5, trace.FileOpened),
		step(7, 5, trace.FileReleased), step(7, 5, trace.FileOpening), step(7, 5, trace.FileReleased),
		step(7, 5, trace.FileOpened), step(7, 5, trace.FileReleased))
	of := func(k string) string { return `[k |-> "` + k + `", n |-> "s5", i |-> 1]` }
	if want := strings.Join([]string{of("opened"), of("opened"), of("opening"), of("released"), of("opened"), of("released")}, ",\n"); !strings.Contains(d, want) {
		t.Errorf("no %q in\n%s", want, d)
	}
}

// The line of a settle names the calls that sent one since the file's last, each with its last byte and whether it writes.
// The write of the crashed client whose bytes it settles, though it ends where the write that settles it does, has the last
// byte that was found; when that write's client lives and it ends past the gap, the lines end before the settle.
func TestASettleNamesTheCallsThatSentOne(t *testing.T) {
	file := func(session uint64, s trace.FileStep, v, w uint64) trace.Record {
		r := step(7, session, s)
		r.Fields[3], r.Fields[4] = v, w
		return r
	}
	const stale = 150
	settle := func(then trace.Record, end uint64) string {
		return lines(t, rec(0, 0, trace.PurgeBegins, 5, 0, 0), rec(0, 0, trace.PurgeBegins, 6, 0, 0), file(4, trace.FileSent, 200, 0), then,
			file(5, trace.FileSettles, 200, stale<<1|1), file(6, trace.FileSettles, end, stale<<1), file(6, trace.FileSettles, end, stale<<1),
			rec(1, 0, trace.PurgeTxn, 8, 0, 0), rec(1, 7, trace.PurgeSize, 100, 1, 0), rec(1, 7, trace.PurgeEntry, 100, 1, 1),
			rec(1, 0, trace.PurgeTxn, 9, 0, 0), rec(1, 7, trace.PurgeNoEntry, 0, 0, 0))
	}
	d := settle(rec(0, 0, trace.PurgeBegins, 4, 0, 0), 300)
	for _, want := range []string{`"sent", n |-> "s4", i |-> 1, b |-> 1]`, `by |-> {<<"s5", 2, TRUE>>, <<"s6", 3, FALSE>>}]`, `entry |-> None]>>, b |-> 0, up |-> FALSE, by |-> {}]`} {
		if !strings.Contains(d, want) {
			t.Errorf("no %q in\n%s", want, d)
		}
	}
	wrote := file(4, trace.FileWrote, 200, 0)
	if d := settle(wrote, 160); strings.Contains(d, `"txn"`) {
		t.Errorf("a settle of a live client's bytes, whose write ends past the gap, has a line in\n%s", d)
	}
	if d := settle(wrote, 300); !strings.Contains(d, `"txn"`) {
		t.Errorf("a settle of a gap that a live client's write ends in has no line in\n%s", d)
	}
	late := lines(t, rec(0, 0, trace.PurgeBegins, 4, 0, 0), file(4, trace.FileSent, 200, 0), file(5, trace.FileSettles, 200, stale<<1|1),
		file(4, trace.FileWrote, 200, 0))
	if want := `"stored", n |-> "s4", i |-> 1, b |-> 1, ok |-> TRUE]`; !strings.Contains(late, want) {
		t.Errorf("a write that a settle was sent during does not end where it was sent to, no %q in\n%s", want, late)
	}
}

// The lines end before a settle that found bytes no write explains but one that a truncate cut or a settle zeroed before,
// or one of the settler's own, which it looks past. A settle zeroes nothing below the byte its punches start at.
func TestASettleIsNotExplainedByAWriteGoneOrTheSettlersOwn(t *testing.T) {
	file := func(session uint64, s trace.FileStep, v, w uint64) trace.Record {
		r := step(7, session, s)
		r.Fields[3], r.Fields[4] = v, w
		return r
	}
	entry := func(index, settles, from uint64) []trace.Record {
		return []trace.Record{rec(1, 0, trace.PurgeTxn, index, 0, 0), rec(1, 7, trace.PurgeSize, 100, 1, 0), rec(1, 7, trace.PurgeEntry, 100, 1, settles),
			rec(1, 7, trace.PurgeRun, 0, 1, from), rec(1, 0, trace.PurgeTxn, index+1, 0, 0), rec(1, 7, trace.PurgeNoEntry, 0, 0, 0)}
	}
	settled := func(from uint64) []trace.Record {
		return append([]trace.Record{file(6, trace.FileSettles, 300, 200<<1|1)}, entry(8, 1, from)...)
	}
	for _, tc := range []struct {
		name  string
		by    uint64
		gone  []trace.Record
		lines int
	}{{"another's write", 5, nil, 2}, {"a write cut since", 5, entry(8, 0, 100), 2}, {"a write settled since", 5, settled(100), 2},
		{"a write a settle spared", 5, settled(150), 4}, {"the settler's own", 6, nil, 0}} {
		recs := []trace.Record{rec(0, 0, trace.PurgeBegins, 5, 0, 0), rec(0, 0, trace.PurgeBegins, 6, 0, 0),
			file(tc.by, trace.FileSent, 150, 0), file(tc.by, trace.FileWrote, 150, 0)}
		recs = append(append(recs, tc.gone...), file(6, trace.FileSettles, 300, 200<<1|1))
		if got := strings.Count(lines(t, append(recs, entry(10, 1, 200)...)...), `"txn"`); got != tc.lines {
			t.Errorf("%s: %d Txn lines, want %d", tc.name, got, tc.lines)
		}
	}
}

// A Txn that grows a file to a size its session set says so; one that commits a write's end does not.
func TestATxnThatSetsALargerSizeSaysSo(t *testing.T) {
	r := step(7, 5, trace.FileResize)
	r.Fields[3] = 300
	d := lines(t, rec(0, 0, trace.PurgeBegins, 5, 0, 0), r,
		rec(1, 0, trace.PurgeTxn, 8, 0, 5), rec(1, 7, trace.PurgeSize, 200, 1, 0),
		rec(1, 0, trace.PurgeTxn, 9, 0, 5), rec(1, 7, trace.PurgeSize, 300, 1, 0))
	if i, j := strings.Index(d, "up |-> FALSE"), strings.Index(d, "up |-> TRUE"); i < 0 || j < i {
		t.Errorf("no growth to 200 that is no call's, then one to 300 that is, in\n%s", d)
	}
}

// A settle names no session in its Txn either, and is not the commit in flight to the size the file has.
func TestASettleIsNotTheCommitInFlightToItsSize(t *testing.T) {
	file := func(session uint64, s trace.FileStep, v, w uint64) trace.Record {
		r := step(7, session, s)
		r.Fields[3], r.Fields[4] = v, w
		return r
	}
	d := lines(t, rec(0, 0, trace.PurgeBegins, 5, 0, 0), rec(0, 0, trace.PurgeBegins, 6, 0, 0), file(4, trace.FileSent, 150, 0),
		file(5, trace.FileCommit, 100, 0), file(6, trace.FileSettles, 200, 150<<1|1),
		rec(1, 0, trace.PurgeTxn, 8, 0, 0), rec(1, 7, trace.PurgeSize, 100, 1, 0), rec(1, 7, trace.PurgeEntry, 100, 1, 1))
	if !strings.Contains(d, `"txn", n |-> ""`) {
		t.Errorf("the settle's Txn is another session's commit in\n%s", d)
	}
}

// Another Txn on a file whose settle is pending is no new settle, and a settle that no call sent keeps its line, which names no caller.
func TestOnlyASettlesFirstTxnNeedsACaller(t *testing.T) {
	settles := step(7, 6, trace.FileSettles)
	settles.Fields[3], settles.Fields[4] = 200, 150<<1|1
	sent := step(7, 4, trace.FileSent)
	sent.Fields[3] = 150
	begins := []trace.Record{rec(0, 0, trace.PurgeBegins, 4, 0, 0), rec(0, 0, trace.PurgeBegins, 6, 0, 0), sent}
	entry := []trace.Record{rec(1, 0, trace.PurgeTxn, 8, 0, 0), rec(1, 7, trace.PurgeSize, 100, 1, 0), rec(1, 7, trace.PurgeEntry, 100, 1, 1)}
	unlink := []trace.Record{rec(1, 0, trace.PurgeTxn, 9, 0, 0), rec(1, 7, trace.PurgeSize, 100, 0, 0)}
	if d := lines(t, slices.Concat(begins, []trace.Record{settles}, entry, unlink)...); strings.Count(d, `"txn"`) != 2 {
		t.Errorf("an unlink while a settle is pending has no line of its own in\n%s", d)
	}
	if d := lines(t, slices.Concat(begins, entry)...); !strings.Contains(d, `up |-> FALSE, by |-> {}]`) {
		t.Errorf("a settle that no call sent has no line in\n%s", d)
	}
}

// A commit of a mount's own names no session in its Txn: the line has the one whose commit to that size is in flight,
// and none once it was answered, or while two sessions have one.
func TestACommitWithNoReplayRecordNamesItsMount(t *testing.T) {
	commit := func(session uint64, s trace.FileStep) trace.Record {
		r := step(7, session, s)
		r.Fields[3] = 200
		return r
	}
	txn := func(index uint64) []trace.Record {
		return []trace.Record{rec(1, 0, trace.PurgeTxn, index, 0, 0), rec(1, 7, trace.PurgeSize, 200, 1, 0)}
	}
	for want, sent := range map[string][]trace.Record{
		`n |-> "s5", f`: {commit(5, trace.FileCommit)},
		`n |-> "s6", f`: {commit(5, trace.FileCommit), commit(5, trace.FileCommitted), commit(6, trace.FileCommit)},
		`n |-> "", f`:   {commit(5, trace.FileCommit), commit(6, trace.FileCommit)},
	} {
		recs := append([]trace.Record{rec(0, 0, trace.PurgeBegins, 5, 0, 0), rec(0, 0, trace.PurgeBegins, 6, 0, 0)}, sent...)
		if d := lines(t, append(recs, txn(8)...)...); !strings.Contains(d, want) {
			t.Errorf("no %q in\n%s", want, d)
		}
	}
}

// A request sent again under a later session keeps the replay key of its first: its Txn's line has the session that
// sent it last by then, and the first's own while no other had, or for another request.
func TestATxnSentAgainNamesTheSessionThatSentIt(t *testing.T) {
	resends := func(session, request uint64) trace.Record {
		return trace.Record{Name: trace.OutFile, Fields: [trace.MaxFields]uint64{0, session, uint64(trace.FileResends), 5, request}}
	}
	txn := []trace.Record{rec(1, 0, trace.PurgeTxn, 8, 0, 5|9<<32), rec(1, 7, trace.PurgeSize, 200, 1, 0)}
	for want, recs := range map[string][]trace.Record{
		`"txn", n |-> "s6"`: append([]trace.Record{resends(6, 9)}, txn...),
		`"txn", n |-> "s7"`: append([]trace.Record{resends(6, 9), resends(7, 9)}, txn...),
		`"txn", n |-> "s5"`: append(append([]trace.Record{resends(6, 11)}, txn...), resends(6, 9)),
	} {
		begins := []trace.Record{rec(0, 0, trace.PurgeBegins, 5, 0, 0), rec(0, 0, trace.PurgeBegins, 6, 0, 0), rec(0, 0, trace.PurgeBegins, 7, 0, 0)}
		if d := lines(t, append(begins, recs...)...); !strings.Contains(d, want) {
			t.Errorf("no %q in\n%s", want, d)
		}
	}
}

// A module is of the files with the most steps, up to a Txn that is whole, and has no Txn on other files alone.
func TestATraceIsPickedByItsBusiestFiles(t *testing.T) {
	var recs []trace.Record
	for ino := range uint64(pickFiles + 1) {
		recs = append(recs, rec(1, 0, trace.PurgeTxn, ino+1, 0, 0), rec(1, ino+1, trace.PurgeSize, 0, 1, 0))
	}
	for i := range uint64(pickRecords) {
		recs = append(recs, step(2+i%pickFiles, 5, trace.FileOpening))
	}
	got := pick(recs)
	if len(got) < pickRecords || len(got) > pickRecords+2 {
		t.Errorf("%d records of %d", len(got), len(recs))
	}
	for _, r := range got {
		if r.Fields[0] == 1 || r.Name == trace.OutPurge && r.Fields[0] == 0 && r.Fields[2] == 1 {
			t.Fatalf("the trace has %v, of the least busy file", r)
		}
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

// A file the purger leaves is a line with the chunk it stopped at. The punch it gave up lands under its own number,
// though a later one of the same chunk is in flight.
func TestAFileLeftIsALineAndItsLatePunchLandsAsItself(t *testing.T) {
	d := lines(t, rec(1, 0, trace.PurgeOwns, 2, 0, 0), rec(1, 7, trace.PurgeEntry, 0, 1, 0),
		rec(1, 7, trace.PurgeRun, 0, 1, 0), rec(1, 7, trace.PurgePunch, 0, 1, 2), rec(1, 7, trace.PurgeStays, 0, 0, 0),
		rec(1, 7, trace.PurgeRun, 0, 1, 0), rec(1, 7, trace.PurgePunch, 0, 2, 2), rec(0, 7, trace.PurgeLanded, 0, 2, 2), rec(0, 7, trace.PurgeLanded, 0, 2, 1))
	for _, want := range []string{`[k |-> "stay", i |-> 1, c |-> 0],
[k |-> "scan"`, `[k |-> "land", t |-> 2],
[k |-> "land", t |-> 1]
`} {
		if !strings.Contains(d, want) {
			t.Errorf("no %q in\n%s", want, d)
		}
	}
}

// A removal of a range takes the entry of each file in it, named or not; one of other files is no step of the trace.
func TestARemovedRangeTakesTheEntriesInIt(t *testing.T) {
	recs := []trace.Record{rec(1, 0, trace.PurgeOwns, 2, 0, 0), rec(1, 0, trace.PurgeTxn, 8, 0, 0), rec(1, 7, trace.PurgeEntry, 0, 1, 0)}
	for _, c := range []struct {
		first, last uint64
		txns        int
	}{{5, 9, 2}, {8, 9, 1}} {
		d := lines(t, pick(append(recs[:3:3], rec(1, 0, trace.PurgeTxn, 9, 0, 0), rec(1, 0, trace.PurgeNoEntries, c.first, c.last, 0)))...)
		if n := strings.Count(d, `"txn"`); n != c.txns || strings.Contains(d, "entry |-> None") != (c.txns == 2) {
			t.Errorf("a removal of files %d to %d: %d txns in\n%s", c.first, c.last, n, d)
		}
	}
}
