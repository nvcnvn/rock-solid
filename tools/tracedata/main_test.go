package main

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/trace"
)

func TestPersistedUnrecordedOnlyForAnIntervalNeverActivated(t *testing.T) {
	const node, pg, iv, d = 3, 7, 16, 5
	peerReply := trace.Record{Name: trace.OutReply, Fields: [trace.MaxFields]uint64{pg, 25, d, iv}}
	activate := trace.Record{Name: trace.OutActivate, Fields: [trace.MaxFields]uint64{pg, iv}}
	for _, c := range []struct {
		name string
		rest []trace.Record
		want int
	}{
		{"never activated", []trace.Record{peerReply}, 1},
		{"activated later", []trace.Record{peerReply, activate}, 0},
	} {
		g := &gen{pgs: []uint64{pg}, lists: map[[3]uint64]bool{}, replies: map[[3]uint64]map[uint64]*reply{
			{node, pg, iv}: {d: {decided: iv}},
		}}
		decide := trace.Record{Name: trace.OutDecide, Fields: [trace.MaxFields]uint64{pg, iv}}
		g.persistedUnrecorded(node, &decide, c.rest)
		if len(g.lines) != c.want {
			t.Errorf("%s: lines %q, want %d", c.name, g.lines, c.want)
		}
	}
}

func TestRecoveryLateOnlyForAReplyItsDecisionReads(t *testing.T) {
	const node, pg, chunk, iv = 1, 7, 9, 3
	decide := func(k uint64) trace.Record {
		return trace.Record{Name: trace.OutDecide, Fields: [trace.MaxFields]uint64{pg, k}}
	}
	for _, c := range []struct {
		name string
		rest []trace.Record
		want bool
	}{
		{"its interval decides next", []trace.Record{decide(iv + 1)}, true},
		{"no decision follows", nil, true},
		{"a later interval decides next", []trace.Record{decide(iv + 2)}, false},
	} {
		g := &gen{decisions: map[[3]uint64]bool{{node, pg, iv}: true}, replies: map[[3]uint64]map[uint64]*reply{
			{node, pg, iv + 1}: {node: {chunks: map[uint64][4]uint64{chunk: {0, 0, 1}}}},
		}}
		if got := g.repliedLater(node, pg, chunk, iv, c.rest); got != c.want {
			t.Errorf("%s: repliedLater %v, want %v", c.name, got, c.want)
		}
	}
}

func TestPastRefusalOnlyAtTheFailOfItsVersion(t *testing.T) {
	const pg, c, v = 7, 9, 1<<32 | 4
	g := runOf(pg, rec(0, trace.OutSend, 1, c, pg, 4096, 1), rec(2, trace.OutPastRefused, c, v), rec(2, trace.OutPastRefused, c, v+1), rec(0, trace.OutFail, c, v), rec(0, trace.OutFail, c, v+2))
	past := slices.DeleteFunc(g.lines, func(l string) bool { return !strings.Contains(l, `"pastrefused"`) })
	if len(past) != 1 || !strings.Contains(past[0], ver(v)) {
		t.Errorf("past refusals %q, want version 1.4's alone", past)
	}
}

func TestRecoveryLateForAReplyListingNothingThatItsDecisionListed(t *testing.T) {
	const node, pg, chunk, iv = 1, 7, 9, 3
	for _, listed := range []bool{false, true} {
		g := &gen{decisions: map[[3]uint64]bool{{node, pg, iv}: true, {node + 1, pg, iv + 1}: true}, listedBy: map[[4]uint64]bool{},
			replies: map[[3]uint64]map[uint64]*reply{{node + 1, pg, iv + 1}: {node: {chunks: map[uint64][4]uint64{chunk: {5, 5, 0}}}}}}
		if listed {
			g.listedBy[[4]uint64{pg, iv + 1, node, chunk}] = true
		}
		if got := g.repliedLater(node, pg, chunk, iv, nil); got != listed {
			t.Errorf("decision listed %v: repliedLater %v", listed, got)
		}
	}
}

func TestMergedSendMovesAfterTheTakeItMergedWith(t *testing.T) {
	const w = 4
	for _, c := range []struct {
		name       string
		unanswered int
		want       []string
	}{
		{"no send since the take", 0, []string{"[take]", "[send]", "[x]"}},
		{"a send since the take", 1, []string{"[send]", "[take]", "[x]"}},
	} {
		g := &gen{lines: []string{"[send]", "[take]", "[x]"}, mergedAt: map[int]int{w: 0}, takenAt: map[int]int{w: 1}, unanswered: map[int]int{w: c.unanswered}}
		g.takeMerged(w)
		if !slices.Equal(g.lines, c.want) {
			t.Errorf("%s: lines %q, want %q", c.name, g.lines, c.want)
		}
	}
}

func rec(node uint32, name trace.Name, f ...uint64) trace.Record {
	r := trace.Record{Node: node, Name: name}
	copy(r.Fields[:], f)
	return r
}

// runOf runs tracedata over a first table naming PG pg alone, then recs.
func runOf(pg uint64, recs ...trace.Record) *gen {
	g := newGen()
	g.run(append([]trace.Record{rec(0, trace.OutTable, 1), rec(0, trace.OutEntry, pg, 1, 1, 2)}, recs...))
	return g
}

func TestRunWritesAPastRefusalAtTheFailOfItsVersion(t *testing.T) {
	const pg, c, v = 7, 9, 1<<32 | 4
	for _, failed := range []bool{false, true} {
		recs := []trace.Record{rec(0, trace.OutSend, 1, c, pg, 4096, 1), rec(2, trace.OutPastRefused, c, v)}
		if failed {
			recs = append(recs, rec(0, trace.OutFail, c, v))
		}
		g := runOf(pg, recs...)
		if got := slices.ContainsFunc(g.lines, func(l string) bool { return strings.Contains(l, `"pastrefused"`) }); got != failed {
			t.Errorf("failed %v: lines %q", failed, g.lines)
		}
	}
}

func TestRunWritesNoPastRefusalAtAFailOfALaterInterval(t *testing.T) {
	const pg, c, v = 7, 9, 1<<32 | 4
	g := runOf(pg, rec(0, trace.OutSend, 1, c, pg, 4096, 1), rec(2, trace.OutPastRefused, c, v),
		rec(0, trace.OutActivate, pg, 2), rec(0, trace.OutFail, c, v))
	if slices.ContainsFunc(g.lines, func(l string) bool { return strings.Contains(l, `"pastrefused"`) }) {
		t.Errorf("lines %q", g.lines)
	}
}

// A recovery write's version may be of an earlier interval than the write, which counts by its own.
func TestRunWritesAPastRefusalOfARecoveryByItsInterval(t *testing.T) {
	const pg, c, v = 7, 9, 1<<32 | 4
	for _, x := range []struct {
		activated uint64
		want      bool
	}{{2, true}, {3, false}} {
		g := runOf(pg, rec(0, trace.OutSend, 1, c, pg, 4096, 1), rec(0, trace.OutActivate, pg, x.activated), rec(2, trace.OutPastRefused, c, v, 2), rec(0, trace.OutFail, c, v))
		if got := slices.ContainsFunc(g.lines, func(l string) bool {
			return strings.Contains(l, `"pastrecover"`) && strings.Contains(l, `iv |-> 2`)
		}); got != x.want {
			t.Errorf("activated %d: lines %q", x.activated, g.lines)
		}
	}
}

func TestRunMovesAMergedSendAfterTheOrderItMergedWith(t *testing.T) {
	const pg, c = 7, 9
	send := rec(0, trace.OutSend, 1, c, pg, 4096, 1)
	g := runOf(pg, send, send, rec(0, trace.OutOrder, 1, c, 1<<32|1, 1), rec(0, trace.OutOrder, 1, c, 1<<32|2, 1))
	kind := regexp.MustCompile(`k \|-> "([a-z]+)"`)
	var kinds []string
	for _, l := range g.lines {
		kinds = append(kinds, kind.FindStringSubmatch(l)[1])
	}
	if want := []string{"send", "order", "send", "order"}; !slices.Equal(kinds, want) {
		t.Errorf("kinds %q, want %q", kinds, want)
	}
}

func TestRunCountsADecisionsListingInRepliedLater(t *testing.T) {
	const pg, c, iv = 7, 9, 3
	for _, listed := range []bool{false, true} {
		recs := []trace.Record{rec(0, trace.OutSend, 1, c, pg, 4096, 1),
			rec(1, trace.OutReply, pg, iv+1, 1, 0), rec(1, trace.OutReplyChunk, 1, c, 1<<32|1, 1<<32|1, 0), rec(1, trace.OutDecide, pg, iv+1)}
		if listed {
			recs = append(recs, rec(1, trace.OutListed, 1, c, 1<<32|1))
		}
		if got := runOf(pg, recs...).repliedLater(1, pg, c, iv, nil); got != listed {
			t.Errorf("decision listed %v: repliedLater %v", listed, got)
		}
	}
}

// A reply's chunk names the version its disk's index mapped as it answered that interval, or, with no record of it, the
// newest it logged.
func TestAReplysChunkNamesTheVersionItsDiskMapped(t *testing.T) {
	const pg, c, iv, v = 7, 9, 2, 1<<32 | 1
	g := runOf(pg, rec(0, trace.OutSend, 1, c, pg, 4096, 1),
		rec(1, trace.OutMapped, 1, c, iv-1, v-1), rec(1, trace.OutMapped, 1, c, iv, v), rec(1, trace.OutReply, pg, iv, 1, 1), rec(1, trace.OutReplyChunk, 1, c, v+1, v+1, 0),
		rec(1, trace.OutReply, pg, iv, 2, 1), rec(1, trace.OutReplyChunk, 2, c, v, v, 0),
		rec(1, trace.OutDecide, pg, iv))
	for _, want := range []string{"[d |-> 1, c |-> 1, whole |-> " + ver(v+1) + ", logged |-> " + ver(v+1) + ", mapped |-> " + ver(v) + ",",
		"[d |-> 2, c |-> 1, whole |-> " + ver(v) + ", logged |-> " + ver(v) + ", mapped |-> " + ver(v) + ","} {
		if !slices.ContainsFunc(g.lines, func(l string) bool { return strings.Contains(l, want) }) {
			t.Errorf("no line has %q: %q", want, g.lines)
		}
	}
}

func TestRunWritesAReplysDoubtInItsPeerLine(t *testing.T) {
	const pg, c, iv, v = 7, 9, 2, 1<<32 | 1
	recs := []trace.Record{rec(0, trace.OutSend, 1, c, pg, 4096, 1),
		rec(1, trace.OutReply, pg, iv, 1, 1), rec(1, trace.OutReplyChunk, 1, c, v, v, 0),
		rec(1, trace.OutReply, pg, iv, 2, 1), rec(1, trace.OutReplyChunk, 2, c, 0, 0, 0), rec(1, trace.OutReplyDoubt, 2, c, v+1),
		rec(1, trace.OutDecide, pg, iv)}
	g := runOf(pg, recs...)
	peer := slices.IndexFunc(g.lines, func(l string) bool { return strings.Contains(l, `"peer"`) })
	if peer < 0 {
		t.Fatalf("no peer line: lines %q", g.lines)
	}
	for _, want := range []string{"[d |-> 1, c |-> 1, whole |-> " + ver(v) + ", logged |-> " + ver(v) + ", mapped |-> " + ver(v) + ", list |-> -1, decided |-> 1, doubt |-> 0, lost |-> FALSE]",
		"[d |-> 2, c |-> 1, whole |-> 0, logged |-> 0, mapped |-> 0, list |-> -1, decided |-> 1, doubt |-> " + ver(v+1) + ", lost |-> FALSE]"} {
		if !strings.Contains(g.lines[peer], want) {
			t.Errorf("peer line %q lacks %q", g.lines[peer], want)
		}
	}
}

func TestRunWritesARestartsDoubtFromItsDisksNextReply(t *testing.T) {
	const pg, c, iv, v = 7, 9, 2, 1<<32 | 1
	send := rec(0, trace.OutSend, 1, c, pg, 4096, 1)
	reply := []trace.Record{rec(0, trace.OutReply, pg, iv, 2, 1), rec(0, trace.OutReplyChunk, 2, c, 0, 0, 0), rec(0, trace.OutReplyDoubt, 2, c, v)}
	for _, tc := range []struct {
		name string
		recs []trace.Record
		want string
	}{
		{"its reply", append([]trace.Record{send, rec(1, trace.EvCrash), rec(1, trace.OutAdopt, 1)}, reply...), "dbt |-> <<" + ver(v) + ">>"},
		{"a reply on its way at the crash", append([]trace.Record{send, rec(1, trace.EvCrash)}, reply...), "dbt |-> <<-1>>"},
		{"no reply", []trace.Record{send, rec(1, trace.EvCrash)}, "dbt |-> <<-1>>"},
		{"a reply after the next crash", append([]trace.Record{send, rec(1, trace.EvCrash), rec(1, trace.OutAdopt, 1), rec(1, trace.EvCrash)}, reply...), "dbt |-> <<-1>>"},
		{"a reply after a persisted decision", append([]trace.Record{send, rec(1, trace.EvCrash), rec(1, trace.OutAdopt, 1), rec(1, trace.OutPersisted, pg, iv, 2)}, reply...), "dbt |-> <<-1>>"},
	} {
		g := runOf(pg, tc.recs...)
		restart := slices.IndexFunc(g.lines, func(l string) bool { return strings.Contains(l, `"restart"`) })
		if restart < 0 || !strings.Contains(g.lines[restart], tc.want) {
			t.Errorf("%s: restart line %d lacks %q: lines %q", tc.name, restart, tc.want, g.lines)
		}
	}
}

func TestRunWritesAReanswerOfASendItsClientHeardBeforeAsReanswered(t *testing.T) {
	const pg, c, v = 7, 9, 1<<32 | 1
	send := rec(0, trace.OutSend, 1, c, pg, 4096, 1)
	reanswer := rec(0, trace.OutReanswer, c, v, 1)
	g := runOf(pg, send, rec(0, trace.OutOrder, 1, c, v, 1), send, reanswer, send, rec(9, trace.OutHeard, 1, v), reanswer)
	if l := g.lines[len(g.lines)-1]; !strings.Contains(l, `"reanswered"`) {
		t.Errorf("last line %q, want a reanswered line: lines %q", l, g.lines)
	}
}

func TestRunWritesALateCopyToNothingAfterTheDecisionThatReadTheReplyBeforeIt(t *testing.T) {
	const pg, c = 7, 9
	reply := func(iv uint64) []trace.Record {
		return []trace.Record{rec(1, trace.OutReply, pg, iv, 2, iv-1), rec(1, trace.OutReplyChunk, 1, c, 1<<32|1, 1<<32|1, 1)}
	}
	recs := []trace.Record{rec(0, trace.OutSend, 1, c, pg, 4096, 1)}
	recs = append(recs, reply(2)...)
	recs = append(recs, rec(1, trace.OutDecide, pg, 2))
	recs = append(recs, reply(3)...)
	recs = append(recs, rec(1, trace.OutRecovered, c, 0, 0, 2), rec(1, trace.OutDecide, pg, 3))
	g := runOf(pg, recs...)
	late := slices.IndexFunc(g.lines, func(l string) bool { return strings.Contains(l, `"recoveredlate"`) })
	peer := slices.IndexFunc(g.lines, func(l string) bool { return strings.Contains(l, `"peer"`) && strings.Contains(l, `iv |-> 3`) })
	if late < 0 || peer < 0 || late < peer {
		t.Errorf("late copy at %d, the decision of interval 3 at %d: lines %q", late, peer, g.lines)
	}
}

func TestRunKeepsALogItsDisksReplyCountedBeforeAPeerLineMovedBeforeAFormat(t *testing.T) {
	const pg, c, iv, v = 7, 9, 2, 1<<32 | 1
	reply := func(d uint64) []trace.Record {
		return []trace.Record{rec(0, trace.OutReply, pg, iv, d, 1), rec(0, trace.OutReplyChunk, 1, c, v, v, 0)}
	}
	recs := []trace.Record{rec(0, trace.OutSend, 1, c, pg, 4096, 1)}
	recs = append(recs, reply(1)...)
	recs = append(recs, reply(2)...)
	recs = append(recs, rec(1, trace.OutFormat, 40), rec(0, trace.OutLogged, c, v), rec(0, trace.OutDecide, pg, iv))
	g := runOf(pg, recs...)
	logged := slices.IndexFunc(g.lines, func(l string) bool { return strings.Contains(l, `"logged", n |-> 1`) })
	peer := slices.IndexFunc(g.lines, func(l string) bool { return strings.Contains(l, `"peer"`) })
	format := slices.IndexFunc(g.lines, func(l string) bool { return strings.Contains(l, `"format"`) })
	if logged < 0 || !(logged < peer && peer < format) {
		t.Errorf("logged at %d, peer at %d, format at %d: lines %q", logged, peer, format, g.lines)
	}
}

func TestRunMapsAFullDisksStepsToTheSpecsFullActions(t *testing.T) {
	const pg, c, v = 7, 9, 1<<32 | 1
	table := func(epoch, iv, mark uint64) []trace.Record {
		return []trace.Record{rec(9, trace.OutTable, epoch), rec(9, trace.OutEntry, pg, iv, 1, 2),
			rec(9, trace.OutMember, pg, 1, 0, 0), rec(9, trace.OutMember, pg, 2, mark, 0), rec(9, trace.OutMember, pg, 3, 0, 0)}
	}
	recs := table(1, 1, 0)
	recs = append(recs, rec(0, trace.OutSend, 1, c, pg, 4096, 1), rec(0, trace.OutOrder, 1, c, v, 1), rec(0, trace.OutOwnFail, c, v),
		rec(1, trace.OutFull), rec(1, trace.OutMemberFail, c, v, 0, 0, 0), rec(0, trace.OutFail, c, v))
	recs = append(recs, table(2, 2, 1)...)
	recs = append(recs, rec(0, trace.OutAdopt, 2), rec(0, trace.OutFullRead, c, 2))
	g := newGen()
	g.run(recs)
	kind := regexp.MustCompile(`k \|-> "([a-z]+)"`)
	var kinds []string
	for _, l := range g.lines {
		kinds = append(kinds, kind.FindStringSubmatch(l)[1])
	}
	if want := []string{"send", "order", "ownfail", "fill", "full", "failfull", "table", "adopt", "fullread"}; !slices.Equal(kinds, want) {
		t.Errorf("kinds %q, want %q", kinds, want)
	}
}

// A disk full for refusing recovery copies logs the writes of its interval until its node adopts the table that marks it
// down, whichever node adopts that first and though a write is ordered only then, so its fill comes there: a write it logs
// later stays after the fill, where the spec's Deliver refuses it. A restart before that ends its store's count as full.
func TestRunFillsADiskThatRefusedCopiesWhereItTakesItsMark(t *testing.T) {
	const pg, c, v = 7, 9, 1 << 32
	table := func(epoch, iv, mark uint64) []trace.Record {
		return []trace.Record{rec(9, trace.OutTable, epoch), rec(9, trace.OutEntry, pg, iv, 1, 2),
			rec(9, trace.OutMember, pg, 1, 0, 0), rec(9, trace.OutMember, pg, 2, mark, 0), rec(9, trace.OutMember, pg, 3, 0, 0)}
	}
	recs := append(table(1, 1, 0), rec(0, trace.OutSend, 1, c, pg, 4096, 1), rec(0, trace.OutSend, 2, c, pg, 4096, 1),
		rec(0, trace.OutOrder, 1, c, v+1, 1), rec(1, trace.OutAccepted, c, v+1), rec(1, trace.OutFull, 1))
	recs = append(append(recs, table(2, 2, 1)...), rec(2, trace.OutAdopt, 2), rec(1, trace.OutAdopt, 1), rec(1, trace.OutLogged, c, v+1),
		rec(0, trace.OutOrder, 2, c, v+2, 1), rec(1, trace.OutAccepted, c, v+2), rec(1, trace.OutLogged, c, v+2))
	for _, tc := range []struct {
		name string
		then []trace.Record
		want []string
	}{
		{"adopts", []trace.Record{rec(1, trace.OutAdopt, 2), rec(1, trace.OutLogged, c, v+3)}, []string{"fill", "adopt", "logged"}},
		{"restarts", []trace.Record{rec(1, trace.EvCrash), rec(1, trace.OutAdopt, 2)}, []string{"restart", "adopt"}},
	} {
		g := newGen()
		g.run(append(slices.Clone(recs), tc.then...))
		kind := regexp.MustCompile(`k \|-> "([a-z]+)"`)
		var kinds []string
		for _, l := range g.lines {
			kinds = append(kinds, kind.FindStringSubmatch(l)[1])
		}
		if want := append([]string{"send", "send", "order", "plan", "table", "adopt", "logged", "adopt", "logged", "order", "logged"}, tc.want...); !slices.Equal(kinds, want) {
			t.Errorf("%s: kinds %q, want %q", tc.name, kinds, want)
		}
	}
}

func TestRunLetsACrashMapAPrimarysOwnCopyOfAnIntervalItLeft(t *testing.T) {
	const pg, c, v = 7, 9, 1<<32 | 1
	for _, left := range []bool{false, true} {
		recs := []trace.Record{rec(0, trace.OutSend, 1, c, pg, 4096, 1),
			rec(0, trace.OutDecide, pg, 2), rec(0, trace.OutActivate, pg, 2), rec(0, trace.OutRecovering, c, 2, 2, v)}
		if left {
			recs = append(recs, rec(1, trace.OutDecide, pg, 3), rec(1, trace.OutActivate, pg, 3))
		}
		g := runOf(pg, append(recs, trace.Record{Node: 0, Name: trace.EvCrash})...)
		replay := slices.IndexFunc(g.lines, func(l string) bool { return strings.Contains(l, `"mayreplay"`) })
		if (replay >= 0) != left {
			t.Errorf("primary left the interval %v: mayreplay at %d, lines %q", left, replay, g.lines)
		}
	}
}

// The spec judges a disk outside the interval as it was when it served the read, so the line stays before what became of it.
func TestRunWritesARecoveryReadWhereItsDiskServedIt(t *testing.T) {
	const pg, c, v = 7, 9, 1<<32 | 1
	g := runOf(pg, rec(0, trace.OutSend, 1, c, pg, 4096, 1), rec(2, trace.OutRecoverRead, c, 2), rec(2, trace.EvCrash),
		rec(0, trace.OutRecoverOrder, c, 3, 2), rec(0, trace.OutRecovered, c, v, 3, 2))
	at := func(k string) int {
		return slices.IndexFunc(g.lines, func(l string) bool { return strings.HasPrefix(l, `[k |-> "`+k+`"`) })
	}
	read := at("read")
	if read < 0 || read > at("restart") || at("restart") > at("recovered") {
		t.Fatalf("lines %q", g.lines)
	}
	if want := `[k |-> "read", d |-> 3, c |-> 1, iv |-> 2]`; g.lines[read] != want {
		t.Errorf("read line %q, want %q", g.lines[read], want)
	}
}

func TestRunMapsAOneSlotChangeToReplaceOnlyOnceTheOldDiskLeftThePool(t *testing.T) {
	const pg = 7
	table := func(epoch, iv, third uint64) []trace.Record {
		return []trace.Record{rec(9, trace.OutTable, epoch), rec(9, trace.OutEntry, pg, iv, 1, 2),
			rec(9, trace.OutMember, pg, 1, 0, 0), rec(9, trace.OutMember, pg, 2, 0, 0), rec(9, trace.OutMember, pg, third, 0, 0)}
	}
	for _, lost := range []bool{false, true} {
		recs := table(1, 1, 3)
		if lost {
			recs = append(recs, rec(9, trace.OutLost, 3))
		}
		g := newGen()
		g.run(append(recs, table(2, 2, 4)...))
		want := `"refill"`
		if lost {
			want = `[k |-> "replace", p |-> 1, old |-> 3, new |-> 4]`
		}
		if len(g.plan) != 1 || !strings.Contains(g.plan[0], want) {
			t.Errorf("disk 3 lost %v: plan %q, want %s", lost, g.plan, want)
		}
	}
}

// Seed 8643 of the primary-change run at min_live 1 (issue #122): a table that refills a lost disk's place and marks another
// member up again is a refill, since the spec's Replace keeps every other mark.
func TestRunMapsAReplaceThatAlsoMarksAMemberToRefill(t *testing.T) {
	const pg = 7
	recs := []trace.Record{rec(9, trace.OutTable, 1), rec(9, trace.OutEntry, pg, 1, 1, 2),
		rec(9, trace.OutMember, pg, 1, 0, 0), rec(9, trace.OutMember, pg, 2, 1, 0), rec(9, trace.OutMember, pg, 3, 0, 0),
		rec(9, trace.OutLost, 3),
		rec(9, trace.OutTable, 2), rec(9, trace.OutEntry, pg, 2, 1, 2),
		rec(9, trace.OutMember, pg, 1, 0, 0), rec(9, trace.OutMember, pg, 2, 0, 0), rec(9, trace.OutMember, pg, 4, 0, 0)}
	g := newGen()
	g.run(recs)
	if len(g.plan) != 1 || !strings.Contains(g.plan[0], `"refill"`) {
		t.Errorf("plan %q, want one refill", g.plan)
	}
}

func TestRunMapsARepairsCopyToARepairedLine(t *testing.T) {
	const pg, c, v = 7, 9, 1<<32 | 1
	recs := []trace.Record{rec(9, trace.OutTable, 1), rec(9, trace.OutEntry, pg, 1, 1, 2),
		rec(9, trace.OutMember, pg, 1, 0, 0), rec(9, trace.OutMember, pg, 2, 0, 0),
		rec(0, trace.OutSend, 1, c, pg, 4096, 1), rec(0, trace.OutOrder, 1, c, v, 1),
		rec(1, trace.OutRepaired, c, 0, v, v), rec(1, trace.OutRepaired, c, 0, v, 1<<32|2)}
	g := newGen()
	g.run(recs)
	var got []string
	for _, l := range g.lines {
		if strings.Contains(l, `"repaired"`) {
			got = append(got, l)
		}
	}
	want := []string{`[k |-> "repaired", n |-> 2, c |-> 1, v |-> 1048577, at |-> 1048577]`,
		`[k |-> "repaired", n |-> 2, c |-> 1, v |-> 1048577, at |-> 1048578]`}
	if !slices.Equal(got, want) {
		t.Errorf("repaired lines %q, want %q", got, want)
	}
}

// Blocks made bad are RotBlock only where the disk later reports their version in doubt.
func TestRunMapsBlocksMadeBadToARotLine(t *testing.T) {
	const pg, c, v = 7, 9, 1<<32 | 1
	recs := []trace.Record{rec(9, trace.OutTable, 1), rec(9, trace.OutEntry, pg, 1, 1, 2),
		rec(9, trace.OutMember, pg, 1, 0, 0), rec(9, trace.OutMember, pg, 2, 0, 0),
		rec(0, trace.OutSend, 1, c, pg, 4096, 1), rec(0, trace.OutOrder, 1, c, v, 1),
		rec(0, trace.OutSend, 2, c+1, pg, 4096, 1),
		rec(9, trace.OutRot, 2, c, 5, v), rec(9, trace.OutRot, 1, c, 5, v),
		rec(9, trace.OutRot, 2, c+1, 5, v), rec(9, trace.OutRot, 2, c, 5, v+1),
		rec(1, trace.OutReply, pg, 1, 2, 1, 0), rec(1, trace.OutReplyChunk, 2, c, 0, 0, 0), rec(1, trace.OutReplyDoubt, 2, c, v)}
	g := newGen()
	g.run(recs)
	var got []string
	for _, l := range g.lines {
		if strings.Contains(l, `"rot"`) {
			got = append(got, l)
		}
	}
	want := []string{`[k |-> "rot", d |-> 2, c |-> 1, v |-> 1048577, need |-> TRUE]`, `[k |-> "rot", d |-> 1, c |-> 1, v |-> 1048577, need |-> FALSE]`,
		`[k |-> "rot", d |-> 2, c |-> 2, v |-> 1048577, need |-> FALSE]`, `[k |-> "rot", d |-> 2, c |-> 1, v |-> 1048578, need |-> FALSE]`}
	if !slices.Equal(got, want) {
		t.Errorf("rot lines %q, want %q", got, want)
	}
}

// A block made bad that its disk repaired before a replay reports the version in doubt is no RotBlock: the repair's
// copy, logged past the bad record, vouches for it, so that doubt has no rot behind it and must fail the check.
func TestRunMapsBlocksRepairedBeforeTheirDoubtToNoRotBlock(t *testing.T) {
	const pg, c, v = 7, 9, 1<<32 | 1
	recs := []trace.Record{rec(9, trace.OutTable, 1), rec(9, trace.OutEntry, pg, 1, 1, 2),
		rec(9, trace.OutMember, pg, 1, 0, 0), rec(9, trace.OutMember, pg, 2, 0, 0),
		rec(0, trace.OutSend, 1, c, pg, 4096, 1), rec(0, trace.OutOrder, 1, c, v, 1),
		rec(9, trace.OutRot, 2, c, 5, v), rec(1, trace.OutRepaired, c, 5, v, v),
		rec(1, trace.OutReply, pg, 1, 2, 1, 0), rec(1, trace.OutReplyChunk, 2, c, 0, 0, 0), rec(1, trace.OutReplyDoubt, 2, c, v)}
	g := newGen()
	g.run(recs)
	for _, l := range g.lines {
		if strings.Contains(l, `"rot"`) && strings.Contains(l, "need |-> TRUE") {
			t.Errorf("rot line %s: its block was repaired before the doubt", l)
		}
	}
}

func TestRunWritesADuplicatedSendsTwoRefusalsAsOne(t *testing.T) {
	const pg, c, v = 7, 9, 1<<32 | 1
	recs := []trace.Record{rec(9, trace.OutTable, 1), rec(9, trace.OutEntry, pg, 1, 1, 2),
		rec(9, trace.OutMember, pg, 1, 0, 0), rec(9, trace.OutMember, pg, 2, 0, 0), rec(9, trace.OutMember, pg, 3, 0, 0),
		rec(0, trace.OutSend, 1, c, pg, 4096, 1), rec(0, trace.OutOrder, 1, c, v, 1),
		rec(1, trace.OutMemberFail, c, v, 0, 0, 1), rec(1, trace.OutMemberFail, c, v, 0, 0, 1), rec(0, trace.OutFail, c, v)}
	g := newGen()
	g.run(recs)
	if n := len(slices.DeleteFunc(slices.Clone(g.lines), func(l string) bool { return !strings.Contains(l, `"unready"`) })); n != 1 {
		t.Errorf("%d unready lines, want 1: %q", n, g.lines)
	}
}

func TestRunPlacesAPeerLineBeforeTheCrashOfADiskThatHadAnswered(t *testing.T) {
	const pg, c, iv, v = 7, 9, 2, 1<<32 | 1
	send := rec(0, trace.OutSend, 1, c, pg, 4096, 1)
	reply := func(d uint64) []trace.Record {
		return []trace.Record{rec(0, trace.OutReply, pg, iv, d, 1), rec(0, trace.OutReplyChunk, d, c, v, v, 0)}
	}
	crash, adopt, decide := []trace.Record{rec(1, trace.EvCrash)}, []trace.Record{rec(1, trace.OutAdopt, 1)}, []trace.Record{rec(0, trace.OutDecide, pg, iv)}
	for _, tc := range []struct {
		name   string
		recs   [][]trace.Record
		before bool
	}{
		{"answered before it crashed", [][]trace.Record{reply(2), crash, reply(1), decide}, true},
		{"its answer on its way as it crashed", [][]trace.Record{crash, reply(2), reply(1), adopt, decide}, true},
		{"its answer on its way as it crashed twice", [][]trace.Record{crash, crash, reply(2), reply(1), decide}, true},
		{"answered after it crashed", [][]trace.Record{reply(1), crash, adopt, reply(2), decide}, false},
		{"answered again after it crashed", [][]trace.Record{reply(2), crash, adopt, reply(2), reply(1), decide}, false},
		{"another answered only after its own crash", [][]trace.Record{reply(2), crash, {rec(0, trace.EvCrash), rec(0, trace.OutAdopt, 1)}, reply(1), decide}, false},
		{"another answered only after its adoption", [][]trace.Record{reply(2), crash, {rec(0, trace.OutAdopt, 1)}, reply(1), decide}, false},
		{"answered before it crashed twice", [][]trace.Record{reply(2), crash, crash, reply(1), decide}, true},
	} {
		g := runOf(pg, append([]trace.Record{send}, slices.Concat(tc.recs...)...)...)
		peer := slices.IndexFunc(g.lines, func(l string) bool { return strings.Contains(l, `"peer"`) })
		restart := slices.IndexFunc(g.lines, func(l string) bool { return strings.Contains(l, `"restart", n |-> 2`) })
		if peer < 0 || restart < 0 || (peer < restart) != tc.before {
			t.Errorf("%s: peer line %d, restart %d: lines %q", tc.name, peer, restart, g.lines)
		}
	}
}

func TestATurnNamesItsLineAfterLinesMove(t *testing.T) {
	for _, c := range []struct {
		name string
		move func(g *gen)
	}{
		{"a line put before it", func(g *gen) { g.lineAt(0, "new") }},
		{"a later line moved before it", func(g *gen) { g.moveBack(3, 1) }},
		{"an earlier line moved after it", func(g *gen) { g.moveLine(0, 3) }},
		{"itself moved back", func(g *gen) { g.moveBack(2, 0) }},
	} {
		g := newGen()
		for _, l := range []string{"a", "b", "turn", "d"} {
			g.line("%s", l)
		}
		g.turnAt[1] = 2
		c.move(g)
		if got := g.lines[g.turnAt[1]]; got != "[turn]" {
			t.Errorf("%s: the turn names %s in %q", c.name, got, g.lines)
		}
	}
}
