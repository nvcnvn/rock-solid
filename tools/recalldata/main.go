// Command recalldata turns a file trace (internal/fsclient's TestConformRecall*), the steps of every mount on one file,
// into the data module the recall model's trace spec, models/recall/trace_recall.tla, reads: the sessions, the run's bounds
// and one line per record. It decides no step; its judgement is the mapping of byte sizes onto the spec's regions
// (sizes), of a session onto a node (node) and of a fence onto a lease's end and a fence (lines).
//
//	recalldata [-module trace_data] recall.trace > trace_data.tla
package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// kind is how a step's line names it, and what its v and w are: sized, v a size; was, w one too;
// dirty, w whether the mount holds writes no commit carried.
type kind struct {
	name              string
	sized, was, dirty bool
}

var kinds = map[trace.FileStep]kind{
	trace.FileOpening:      {"opening", false, false, false},
	trace.FileOpened:       {"opened", false, false, true},
	trace.FileReleased:     {"released", false, false, true},
	trace.FileSent:         {"sent", true, false, false},
	trace.FileUnwritten:    {"unwritten", true, false, false},
	trace.FileWrote:        {"wrote", true, false, true},
	trace.FileBuffered:     {"buffered", true, false, true},
	trace.FileRaise:        {"raise", true, true, false},
	trace.FileCommit:       {"commit", true, true, false},
	trace.FileCommitted:    {"committed", true, false, true},
	trace.FileRefused:      {"refused", false, false, true},
	trace.FileUnanswered:   {"refused", false, false, true},
	trace.FileLost:         {"lost", false, false, true},
	trace.FileFlushed:      {"flushed", false, false, true},
	trace.FileSync:         {"sync", false, false, true},
	trace.FileSynced:       {"synced", false, false, true},
	trace.FileUnsynced:     {"unsynced", false, false, true},
	trace.FileTruncate:     {"truncate", true, true, false},
	trace.FileResize:       {"resize", true, true, false},
	trace.FileTruncated:    {"truncated", true, false, true},
	trace.FileTimes:        {"times", true, true, false},
	trace.FileTimed:        {"timed", true, false, true},
	trace.FileLocked:       {"locked", false, false, true},
	trace.FileSettled:      {"settled", false, false, true},
	trace.FileLockShared:   {"lockshared", false, false, true},
	trace.FileUnlockShared: {"unlockshared", false, false, true},
	trace.FileUnlock:       {"unlock", false, false, true},
	trace.FileKept:         {"kept", false, false, true},
	trace.FileFree:         {"free", false, false, false},
	trace.FileUnlocked:     {"unlocked", false, false, true},
	trace.FileDrain:        {"drain", false, false, false},
	trace.FileDrained:      {"drained", true, false, false},
	trace.FileAdopted:      {"adopted", false, false, true},
	trace.FileFenced:       {"fenced", false, false, false},
	trace.FileShown:        {"shown", false, false, true},
	trace.FileSettles:      {"settles", true, false, false},
	trace.FileGapSettled:   {"gapsettled", true, false, true},
}

// sizes maps byte sizes onto the spec's sizes, counts of regions: a region ends at each size the
// run names, so a write is one of the region that ends where it does and leaves the size there.
// The spec's file starts one region long; that region stands for the empty file.
type sizes map[uint64]int

func newSizes(recs []trace.Record) sizes {
	all := []uint64{0}
	for _, r := range recs {
		k := kinds[trace.FileStep(r.Fields[2])]
		if k.sized {
			all = append(all, r.Fields[3])
		}
		if k.was {
			all = append(all, r.Fields[4])
		}
	}
	slices.Sort(all)
	s := sizes{}
	for i, v := range slices.Compact(all) {
		s[v] = i + 1
	}
	return s
}

// node is the spec's node of a session: a mount that takes a new session after a fence is a new
// node, as the spec's fenced node stays fenced.
func node(session uint64) string { return fmt.Sprintf("s%d", session) }

func boolTLA(b bool) string {
	if b {
		return "TRUE"
	}
	return "FALSE"
}

// errLock ends a trace at a step of a lock the spec does not have: its lock is exclusive, of one
// kind, and never changes mode. The lines before are a behavior of the spec, or not, all the same.
var errLock = errors.New("a shared lock, a flock or a change of a lock's mode, which the spec does not have")

// errUndone ends a trace at the undoing of a failed direct write: the spec has no write that is taken back.
var errUndone = errors.New("a failed direct write's undoing, which the spec does not have")

// written reports whether step is one of a write, whose w has its first byte over its dirty bit.
func written(step trace.FileStep) bool {
	return step == trace.FileSent || step == trace.FileUnwritten || step == trace.FileWrote || step == trace.FileBuffered
}

// covered are the spec's sizes at the ends of the regions a write from start to end covers.
func (s sizes) covered(start, end uint64) []int {
	var at []int
	for b, i := range s {
		if b > start && b <= end {
			at = append(at, i)
		}
	}
	slices.Sort(at)
	return at
}

// errGone ends a trace at a sync that found its file freed: the spec has no file that goes.
var errGone = errors.New("a sync of a file its owner freed, which the spec does not have")

// lines are the spec lines of r. A write is one of each region it covers. A fence is two, the end of the session's lease before it, which
// no mount records: its session serves nothing from then on. So is an attribute answer recorded, as
// a mount records only one it gives with its lease run out. syncs numbers the FLUSHes and FSYNCs,
// and waits says that r's write is answered with the sync after it.
func lines(r *trace.Record, s sizes, syncs map[uint64]int, waits bool) ([]string, error) {
	step, v, w := trace.FileStep(r.Fields[2]), r.Fields[3], r.Fields[4]
	k, ok := kinds[step]
	if written(step) {
		var ls []string
		for _, i := range s.covered(w>>1, v) {
			ls = append(ls, writeLine(k.name, r.Fields[1], i, waits, !k.dirty || w&1 != 0))
		}
		return ls, nil
	}
	switch step {
	case trace.FileRekeyed:
		return nil, errLock
	case trace.FileUndone:
		return nil, errUndone
	case trace.FileGone:
		return nil, errGone
	}
	if !ok {
		return nil, fmt.Errorf("step %d has no spec action", step)
	}
	n, of := node(r.Fields[1]), ""
	switch step {
	case trace.FileLocked, trace.FileSettled, trace.FileLockShared:
		if v != uint64(meta.LockExclusive) {
			return nil, errLock
		}
	case trace.FileRefused, trace.FileUnanswered:
		of = kinds[trace.FileStep(v)].name
	case trace.FileFenced, trace.FileShown:
		return []string{fmt.Sprintf(`[k |-> "lapsed", n |-> %q, dirty |-> TRUE]`, n), fmt.Sprintf(`[k |-> %q, n |-> %q, dirty |-> TRUE]`, k.name, n)}, nil
	}
	l := fmt.Sprintf(`[k |-> %q, n |-> %q`, k.name, n)
	if k.sized {
		l += fmt.Sprintf(", v |-> %d", s[v])
	}
	if k.was {
		l += fmt.Sprintf(", was |-> %d", s[w])
	}
	if of != "" {
		l += fmt.Sprintf(", of |-> %q", of)
	}
	if step == trace.FileSync || step == trace.FileSynced || step == trace.FileUnsynced {
		if _, ok := syncs[v]; !ok {
			syncs[v] = len(syncs) + 1
		}
		l += fmt.Sprintf(", id |-> %d", syncs[v])
	}
	if step == trace.FileDrain {
		l += ", settle |-> " + boolTLA(w&2 != 0)
	}
	if step == trace.FileDrained {
		l += ", cut |-> " + boolTLA(w != 0)
	}
	if step == trace.FileSync {
		l += ", write |-> " + boolTLA(w&2 != 0)
	}
	if of != "" {
		l += ", known |-> " + boolTLA(step == trace.FileRefused)
	}
	if step == trace.FileUnlockShared {
		l += ", left |-> " + boolTLA(v != 0)
	}
	if step == trace.FileAdopted {
		l += ", lost |-> " + boolTLA(v != 0)
	}
	return []string{l + ", dirty |-> " + boolTLA(!k.dirty || w&1 != 0) + "]"}, nil
}

func writeLine(name string, session uint64, size int, waits, dirty bool) string {
	of := ""
	if name == "wrote" {
		of = ", waits |-> " + boolTLA(waits)
	}
	return fmt.Sprintf(`[k |-> %q, n |-> %q, v |-> %d%s, dirty |-> %s]`, name, node(session), size, of, boolTLA(dirty))
}

// module is the data module of recs, a trace of one file.
func module(name string, recs []trace.Record) (string, error) {
	var nodes, out []string
	var ino uint64
	count := map[trace.FileStep]int{}
	acts := map[string]bool{}
	recs = slices.Clone(recs)
	for _, r := range recs {
		if r.Name != trace.OutFile {
			return "", fmt.Errorf("record %s is no step of a file", r.Name)
		}
		switch f := r.Fields[0]; {
		case f == 0:
			continue
		case ino == 0:
			ino = f
		case ino != f:
			return "", fmt.Errorf("a trace of two files, %#x and %#x", ino, f)
		}
		n := node(r.Fields[1])
		if !slices.Contains(nodes, n) {
			nodes = append(nodes, n)
		}
		if step := trace.FileStep(r.Fields[2]); step != trace.FileOpening && step != trace.FileFenced {
			acts[n] = true
		}
	}
	// A session that only sent opens and heard of none may have opened the file or not, at every later line: k of them are 2^k states a
	// line. An open that never lands is a behavior of the spec too, so leaving them out can fail a good trace but pass no bad one.
	if len(acts) > 0 {
		nodes = slices.DeleteFunc(nodes, func(n string) bool { return !acts[n] })
	}
	// Who sent a Txn again is of the purge model's traces alone.
	recs = slices.DeleteFunc(recs, func(r trace.Record) bool {
		step := trace.FileStep(r.Fields[2])
		return !slices.Contains(nodes, node(r.Fields[1])) || step == trace.FileResends
	})
	if len(recs) == 0 {
		return "", fmt.Errorf("the trace holds no step of a file")
	}
	s, syncs := newSizes(recs), map[uint64]int{}
	cut, writes := "", 0
	for i, r := range recs {
		waits := trace.FileStep(r.Fields[2]) == trace.FileWrote && i+1 < len(recs) && recs[i+1].Fields[1] == r.Fields[1] &&
			trace.FileStep(recs[i+1].Fields[2]) == trace.FileSync && recs[i+1].Fields[4]&2 != 0
		ls, err := lines(&r, s, syncs, waits)
		if (err == errLock || err == errUndone || err == errGone) && i > 0 {
			cut = fmt.Sprintf("\\* Cut at record %d of %d: %v.\n", i+1, len(recs), err)
			break
		}
		if err != nil {
			return "", err
		}
		count[trace.FileStep(r.Fields[2])]++
		if written(trace.FileStep(r.Fields[2])) {
			writes += len(ls)
		}
		out = append(out, ls...)
	}
	of := func(steps ...trace.FileStep) (n int) {
		for _, k := range steps {
			n += count[k]
		}
		return n
	}
	var b strings.Builder
	fmt.Fprintf(&b, "---- MODULE %s ----\nEXTENDS Integers\n%s", name, cut)
	fmt.Fprintf(&b, "TNodes == {%q}\n", nodes)
	fmt.Fprintf(&b, "TRegions == 0 .. %d\n", len(s)-1)
	fmt.Fprintf(&b, "TMaxHandles == %d\n", 1+of(trace.FileOpening))
	fmt.Fprintf(&b, "TMaxWrites == %d\n", writes)
	fmt.Fprintf(&b, "TMaxLost == %d\n", of(trace.FileRefused, trace.FileUnanswered, trace.FileLost, trace.FileReleased, trace.FileAdopted))
	fmt.Fprintf(&b, "TMaxLapses == %d\n", of(trace.FileFenced, trace.FileShown))
	fmt.Fprintf(&b, "TMaxResends == %d\n", of(trace.FileDrain))
	fmt.Fprintf(&b, "TMaxTruncates == %d\n", of(trace.FileTruncate, trace.FileResize))
	fmt.Fprintf(&b, "TMaxLocks == %d\n", of(trace.FileLocked, trace.FileSettled, trace.FileLockShared))
	fmt.Fprintf(&b, "TMaxSetTimes == %d\n", of(trace.FileTimes))
	fmt.Fprintf(&b, "Trace == <<\n%s\n>>\n====\n", strings.Join(out, ",\n"))
	return strings.NewReplacer(`{["`, `{"`, `"]}`, `"}`, `" "`, `", "`).Replace(b.String()), nil
}

func main() {
	name := flag.String("module", "trace_data", "name of the module written")
	flag.Parse()
	if err := run(*name, flag.Arg(0)); err != nil {
		fmt.Fprintln(os.Stderr, "recalldata:", err)
		os.Exit(1)
	}
}

func run(name, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	var recs []trace.Record
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		r, err := trace.Parse(sc.Bytes())
		if err != nil {
			return err
		}
		recs = append(recs, r)
	}
	if err := sc.Err(); err != nil {
		return err
	}
	m, err := module(name, recs)
	if err != nil {
		return err
	}
	_, err = os.Stdout.WriteString(m)
	return err
}
