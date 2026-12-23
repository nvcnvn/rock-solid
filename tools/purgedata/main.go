// Command purgedata turns a purge trace (internal/meta's TestConformPurge*), the steps of a group's files' owner, its
// purger, its Txns and its clients on up to a few files, into the data module the purge model's trace spec,
// models/purge/trace_purge.tla, reads: the files, the sessions, the run's bounds and one line per step. It decides no
// step; its judgement is the mapping of byte positions onto the spec's bytes (bytes), of a replica's session table onto
// the spec's fences (table), and of a group's many replicas onto its one owner and one log (lines).
//
//	purgedata [-module trace_data] purge.trace > trace_data.tla
package main

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// file is what the log's Txns so far left of a file.
type file struct {
	size, links, end, holeLo, holeHi uint64
	// there says that a Txn made it: one refused before left it as missing as it was.
	there, gone, pending        bool
	start, upTo, skipLo, skipHi uint64
	settles                     bool
}

// created is a file as its create leaves it, which the spec's files are from the start.
var created = file{links: 1, end: 1}

// table is the newest session table a replica took: its version, and the newest acknowledged.
type table struct{ version, acked uint64 }

type module struct {
	files    []uint64
	sessions []uint64
	// places are the positions within a chunk that the run names: the spec's chunk has a byte for each, so
	// order and equality of positions hold and distances do not.
	places []uint64
	chunks uint64

	now    map[uint64]*file
	fences map[uint64]uint64
	tables map[uint32]table
	fenced map[uint64]bool
	acked  map[uint64]bool
	owner  uint32
	term   uint64
	grace  bool
	index  [2]uint64
	count  map[string]int
	out    []string
	// owned is the line of the newest owner's start, and freed the files a Txn it did not propose freed since.
	owned int
	freed []uint64
}

func node(session uint64) string { return fmt.Sprintf("s%d", session) }

func boolTLA(b bool) string { return strings.ToUpper(fmt.Sprint(b)) }

func (m *module) file(ino uint64) int { return slices.Index(m.files, ino) + 1 }

// at is the spec's byte of byte position b.
func (m *module) at(b uint64) uint64 {
	return b/core.ChunkSize*uint64(len(m.places)) + uint64(slices.Index(m.places, b%core.ChunkSize))
}

// span is the set of chunks from up to to, but for lo up to hi.
func span(from, to, lo, hi uint64) string {
	var s []string
	for c := from; c < to; c++ {
		if c < lo || c >= hi {
			s = append(s, fmt.Sprint(c))
		}
	}
	return "{" + strings.Join(s, ", ") + "}"
}

func (m *module) state(f *file) string {
	entry := "None"
	if f.pending {
		entry = fmt.Sprintf("<<%d, %s, %s>>", m.at(f.start), span(f.start/core.ChunkSize, f.upTo, f.skipLo, f.skipHi), boolTLA(f.settles))
	}
	return fmt.Sprintf("[size |-> %d, alloc |-> %s, linked |-> %s, gone |-> %s, entry |-> %s]",
		m.at(f.size), span(0, f.end, f.holeLo, f.holeHi), boolTLA(f.links > 0), boolTLA(f.gone), entry)
}

func (m *module) line(k, format string, args ...any) {
	m.count[k]++
	l := fmt.Sprintf("[k |-> %q", k)
	if format != "" {
		l += ", " + fmt.Sprintf(format, args...)
	}
	m.out = append(m.out, l+"]")
}

// table adds a fence line for each session the owner's table first shows fenced, and an ack line for each whose
// fence it first shows acknowledged: the spec's one table is the one its owner goes by.
func (m *module) table() {
	t := m.tables[m.owner]
	for _, s := range m.sessions {
		v := m.fences[s]
		if v != 0 && v <= t.version && !m.fenced[s] {
			m.fenced[s] = true
			m.line("fence", "n |-> %q", node(s))
		}
		if v != 0 && v <= t.acked && !m.acked[s] {
			m.acked[s] = true
			m.line("ack", "n |-> %q", node(s))
		}
	}
}

// began writes the line of the newest owner's start: with the files a Txn of an earlier owner's freed in its grace period.
func (m *module) began() {
	if m.owned >= 0 {
		var late []string
		for _, ino := range m.freed {
			late = append(late, fmt.Sprint(m.file(ino)))
		}
		m.out[m.owned] = fmt.Sprintf("[k |-> \"own\", late |-> {%s}]", strings.Join(late, ", "))
	}
	m.owned, m.freed = -1, nil
}

func positions(r *trace.Record) []uint64 {
	switch step := trace.PurgeStep(r.Fields[1]); {
	case r.Name != trace.OutPurge:
		return nil
	case step == trace.PurgeSize, step == trace.PurgeEntry:
		return r.Fields[2:3]
	}
	return nil
}

func reach(r *trace.Record) uint64 {
	switch step := trace.PurgeStep(r.Fields[1]); {
	case r.Name != trace.OutPurge:
		return 0
	case step == trace.PurgeAlloc:
		return r.Fields[2]
	case step == trace.PurgeEntry:
		return r.Fields[3]
	case step == trace.PurgeSize:
		return r.Fields[2]/core.ChunkSize + 1
	}
	return 0
}

func (m *module) read(recs []trace.Record) error {
	m.places, m.chunks = []uint64{0}, 1
	for i := range recs {
		r := &recs[i]
		if r.Name != trace.OutPurge && r.Name != trace.OutFile {
			return fmt.Errorf("record %s is no step of a purge", r.Name)
		}
		if ino := r.Fields[0]; ino != 0 && !slices.Contains(m.files, ino) {
			m.files = append(m.files, ino)
		}
		if r.Name == trace.OutPurge && trace.PurgeStep(r.Fields[1]) == trace.PurgeBegins {
			m.sessions = append(m.sessions, r.Fields[2])
		}
		for _, b := range positions(r) {
			m.places = append(m.places, b%core.ChunkSize)
		}
		m.chunks = max(m.chunks, reach(r))
	}
	slices.Sort(m.files)
	slices.Sort(m.places)
	m.places = slices.Compact(m.places)
	if len(m.files) == 0 || len(m.sessions) == 0 {
		return fmt.Errorf("the trace holds %d files and %d sessions", len(m.files), len(m.sessions))
	}
	m.now, m.fences, m.tables = map[uint64]*file{}, map[uint64]uint64{}, map[uint32]table{}
	m.fenced, m.acked, m.count = map[uint64]bool{}, map[uint64]bool{}, map[string]int{}
	for _, ino := range m.files {
		f := created
		m.now[ino] = &f
	}
	m.owned = -1
	// stale has the records of a Txn a replica applies after another did skipped, up to its next record of
	// another kind; dirty the files the Txn at hand named.
	stale := map[uint32]bool{}
	dirty := false
	flush := func() {
		if !dirty {
			return
		}
		dirty = false
		var fs []string
		for _, ino := range m.files {
			fs = append(fs, m.state(m.now[ino]))
		}
		m.line("txn", "f |-> <<%s>>", strings.Join(fs, ", "))
	}
	for i := range recs {
		r := &recs[i]
		if r.Name == trace.OutPurge && r.Fields[1] >= uint64(trace.PurgeSize) && r.Fields[1] <= uint64(trace.PurgeNoEntry) {
			if !stale[r.Node] {
				if err := m.left(r); err != nil {
					return fmt.Errorf("record %d: %w", i+1, err)
				}
				dirty = true
			}
			continue
		}
		flush()
		if err := m.step(r, stale); err != nil {
			return fmt.Errorf("record %d: %w", i+1, err)
		}
	}
	flush()
	m.began()
	return nil
}

// left takes what a Txn left of a file.
func (m *module) left(r *trace.Record) error {
	f, a, b, c := m.now[r.Fields[0]], r.Fields[2], r.Fields[3], r.Fields[4]
	switch trace.PurgeStep(r.Fields[1]) {
	case trace.PurgeSize:
		if f.gone {
			return fmt.Errorf("file %d is there again", r.Fields[0])
		}
		f.size, f.links, f.there = a, b, true
	case trace.PurgeAlloc:
		f.end, f.holeLo, f.holeHi = a, b, c
	case trace.PurgeGone:
		if m.grace && f.there && !f.gone {
			m.freed = append(m.freed, r.Fields[0])
		}
		f.gone = f.there
	case trace.PurgeEntry:
		f.pending, f.start, f.upTo, f.settles = true, a, b, c != 0
	case trace.PurgeEntryHole:
		f.skipLo, f.skipHi = a, b
	case trace.PurgeNoEntry:
		f.pending = false
	}
	return nil
}

func (m *module) step(r *trace.Record, stale map[uint32]bool) error {
	if r.Name == trace.OutFile {
		names := map[trace.FileStep]string{trace.FileOpening: "opening", trace.FileOpened: "opened", trace.FileReleased: "released"}
		k, ok := names[trace.FileStep(r.Fields[2])]
		if !ok {
			return fmt.Errorf("file step %d has no line", r.Fields[2])
		}
		m.line(k, "n |-> %q, i |-> %d", node(r.Fields[1]), m.file(r.Fields[0]))
		return nil
	}
	step, a, b, c := trace.PurgeStep(r.Fields[1]), r.Fields[2], r.Fields[3], r.Fields[4]
	i, n := m.file(r.Fields[0]), node(a)
	switch step {
	case trace.PurgeTxn:
		// The first replica to apply a Txn is the one whose records count.
		at := [2]uint64{a, b}
		stale[r.Node] = slices.Compare(at[:], m.index[:]) <= 0
		if !stale[r.Node] {
			m.index = at
		}
	case trace.PurgeBegins:
		m.line("begin", "n |-> %q", n)
	case trace.PurgeFences:
		m.fences[a] = b
	case trace.PurgeTable:
		m.tables[r.Node] = table{a, b}
		if r.Node == m.owner {
			m.table()
		}
	case trace.PurgeOwns:
		if a <= m.term {
			return fmt.Errorf("node %d owns the files in term %d after one of term %d", r.Node, a, m.term)
		}
		m.began()
		m.owner, m.term, m.grace = r.Node, a, true
		m.owned = len(m.out)
		m.line("own", "")
		m.table()
	case trace.PurgeGraceEnds:
		m.line("grace", "")
		m.grace = false
		m.began()
	case trace.PurgeOpen:
		m.line("open", "n |-> %q, i |-> %d, ok |-> %s", n, i, boolTLA(c != 0))
	case trace.PurgeReopen:
		m.line("reopen", "n |-> %q, i |-> %d", n, i)
	case trace.PurgeReclaimed:
		m.line("reclaimed", "n |-> %q, own |-> %s, counted |-> %s", n, boolTLA(b == m.term), boolTLA(c != 0))
	case trace.PurgeClose:
		m.line("close", "n |-> %q, i |-> %d", n, i)
	case trace.PurgeLeft:
		if r.Node == m.owner {
			m.line("left", "n |-> %q, i |-> %d", n, i)
		}
	default:
		return fmt.Errorf("step %d has no line", step)
	}
	return nil
}

// data is the data module of recs.
func data(name string, recs []trace.Record) (string, error) {
	var m module
	if err := m.read(recs); err != nil {
		return "", err
	}
	var nodes, files []string
	for _, s := range m.sessions {
		nodes = append(nodes, fmt.Sprintf("%q", node(s)))
	}
	for i := range m.files {
		files = append(files, fmt.Sprint(i+1))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "---- MODULE %s ----\nEXTENDS Integers\nLOCAL None == <<>>\n", name)
	fmt.Fprintf(&b, "TInodes == {%s}\nTNodes == {%s}\n", strings.Join(files, ", "), strings.Join(nodes, ", "))
	fmt.Fprintf(&b, "TChunkBlocks == %d\nTChunks == %d\n", len(m.places), m.chunks)
	fmt.Fprintf(&b, "TMaxTxns == %d\nTMaxFences == %d\nTMaxFailovers == %d\n", m.count["txn"], m.count["fence"], m.count["own"])
	fmt.Fprintf(&b, "Trace == <<\n%s\n>>\n====\n", strings.Join(m.out, ",\n"))
	return b.String(), nil
}

func main() {
	name := flag.String("module", "trace_data", "name of the module written")
	flag.Parse()
	if err := run(*name, flag.Arg(0)); err != nil {
		fmt.Fprintln(os.Stderr, "purgedata:", err)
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
	d, err := data(name, recs)
	if err != nil {
		return err
	}
	_, err = os.Stdout.WriteString(d)
	return err
}
