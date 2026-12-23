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
	"cmp"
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

// punch is a punch a purger sent, line punch's number: where to, from which node, and its token there.
type punch struct {
	number                      int
	ino, at, incarnation, token uint64
	node                        uint32
}

// write is a session's write of file ino, its last byte at.
type write struct{ session, ino, at uint64 }

// past is a file as it was until line at.
type past struct {
	at int
	f  file
}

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
	out    []string
	// run is the run of entries a purger took last, not yet a line, and sent the punches not known to have landed.
	run     []trace.Record
	sent    []punch
	punches int
	// lands says that the run records the landings of punches itself, not by their answers alone.
	lands bool
	// writes are the chunk writes in flight, and was what each file was before each line that changed it.
	writing []write
	was     map[uint64][]past
	// raised are the records of the writes whose chunk a Txn just raised the allocation for.
	raised map[int]bool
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
	case fileStep(r, trace.FileSent):
		return r.Fields[3:4]
	case r.Name != trace.OutPurge:
		return nil
	case step == trace.PurgeCounted:
		return r.Fields[4:5]
	case step == trace.PurgeSize, step == trace.PurgeEntry, step == trace.PurgeWrote:
		return r.Fields[2:3]
	case step == trace.PurgePunch:
		return []uint64{r.Fields[2] & (1<<32 - 1)}
	case step == trace.PurgeRun:
		return r.Fields[4:5]
	}
	return nil
}

func reach(r *trace.Record) uint64 {
	switch step := trace.PurgeStep(r.Fields[1]); {
	case fileStep(r, trace.FileSent):
		return r.Fields[3]/core.ChunkSize + 1
	case r.Name != trace.OutPurge:
		return 0
	case step == trace.PurgeCounted:
		return r.Fields[4]/core.ChunkSize + 1
	case step == trace.PurgeAlloc:
		return r.Fields[2]
	case step == trace.PurgeEntry:
		return r.Fields[3]
	case step == trace.PurgeSize, step == trace.PurgeWrote:
		return r.Fields[2]/core.ChunkSize + 1
	case step == trace.PurgeFresh:
		return r.Fields[2] + 1
	}
	return 0
}

func fileStep(r *trace.Record, step trace.FileStep) bool {
	return r.Name == trace.OutFile && trace.FileStep(r.Fields[2]) == step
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
		m.lands = m.lands || r.Name == trace.OutPurge && trace.PurgeStep(r.Fields[1]) == trace.PurgeLanded
		for _, b := range positions(r) {
			m.places = append(m.places, b%core.ChunkSize)
		}
		m.chunks = max(m.chunks, reach(r))
	}
	slices.Sort(m.files)
	slices.Sort(m.places)
	m.places = slices.Compact(m.places)
	if len(m.files) == 0 {
		return fmt.Errorf("the trace holds no step of a file")
	}
	m.now, m.fences, m.tables = map[uint64]*file{}, map[uint64]uint64{}, map[uint32]table{}
	m.fenced, m.acked = map[uint64]bool{}, map[uint64]bool{}
	m.was, m.raised = map[uint64][]past{}, map[int]bool{}
	for _, ino := range m.files {
		f := created
		m.now[ino] = &f
	}
	m.owned = -1
	// stale has the records of a Txn a replica applies after another did skipped, up to its next record of
	// another kind; dirty the files the Txn at hand named.
	stale := map[uint32]bool{}
	dirty := false
	was := map[uint64]file{}
	by := uint64(0)
	flush := func(at int) {
		m.took()
		if !dirty {
			return
		}
		dirty = false
		var fs []string
		first := uint64(0)
		for _, ino := range m.files {
			f := *m.now[ino]
			fs = append(fs, m.state(&f))
			if raised(was[ino], f) {
				first = m.writes(ino, by, was[ino], f, recs, at)
			}
			if was[ino] != f {
				m.was[ino] = append(m.was[ino], past{len(m.out), was[ino]})
			}
			was[ino] = f
		}
		who := ""
		if slices.Contains(m.sessions, by) {
			who = node(by)
		}
		m.line("txn", "n |-> %q, f |-> <<%s>>, b |-> %d", who, strings.Join(fs, ", "), first)
	}
	for _, ino := range m.files {
		was[ino] = created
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
		if n := len(m.run); n == 0 || r.Name != trace.OutPurge || trace.PurgeStep(r.Fields[1]) != trace.PurgeRun || r.Fields[2] <= m.run[n-1].Fields[2] {
			flush(i)
		}
		if r.Name == trace.OutPurge && trace.PurgeStep(r.Fields[1]) == trace.PurgeTxn {
			by = r.Fields[4]
		}
		if m.raised[i] {
			m.writing = append(m.writing, write{r.Fields[1], r.Fields[0], m.at(r.Fields[3]) - 1})
			continue
		}
		if err := m.step(r, stale); err != nil {
			return fmt.Errorf("record %d: %w", i+1, err)
		}
	}
	flush(len(recs))
	m.began()
	return nil
}

// held reports whether f's allocation has chunk c.
func (f file) held(c uint64) bool { return c < f.end && (c < f.holeLo || c >= f.holeHi) }

// raised reports whether a Txn that left f of a file that was as old gave it a chunk.
func raised(old, f file) bool {
	for c := range f.end {
		if f.held(c) && !old.held(c) {
			return true
		}
	}
	return false
}

// writes is the spec's byte of the write that a raise of file ino by a session's Txn was for: the last one the
// session, or the run itself, then wrote, or of a write that never came the first of the lowest chunk raised.
func (m *module) writes(ino, session uint64, old, f file, recs []trace.Record, at int) uint64 {
	for i := at; i < len(recs); i++ {
		r := &recs[i]
		if fileStep(r, trace.FileSent) && r.Fields[0] == ino && r.Fields[1] == session && !m.raised[i] {
			m.raised[i] = true
			return m.at(r.Fields[3]) - 1
		}
		if r.Name == trace.OutPurge && r.Fields[0] == ino && trace.PurgeStep(r.Fields[1]) == trace.PurgeWrote {
			return m.at(r.Fields[2]) - 1
		}
		if r.Name == trace.OutPurge && r.Fields[0] == ino && trace.PurgeStep(r.Fields[1]) == trace.PurgeSize {
			break
		}
	}
	c := uint64(0)
	for !f.held(c) || old.held(c) {
		c++
	}
	return m.at(c * core.ChunkSize)
}

// took writes the line of the run the purger took last, if it has none: its files, and the byte each one's punches start at.
func (m *module) took() {
	if len(m.run) == 0 {
		return
	}
	starts, files := make([]string, len(m.files)), []string{}
	for i := range starts {
		starts[i] = "0"
	}
	for _, r := range m.run {
		i := m.file(r.Fields[0])
		files, starts[i-1] = append(files, fmt.Sprint(i)), fmt.Sprint(m.at(r.Fields[4]))
	}
	m.run = m.run[:0]
	m.line("scan", "run |-> {%s}, start |-> <<%s>>", strings.Join(files, ", "), strings.Join(starts, ", "))
}

// landed writes the line of a punch that a store took, the first sent of those that is says it may be. One
// refused, or failed as its store restarted, may land later, or never: it has no line.
func (m *module) landed(ok bool, is func(p punch) bool) {
	if i := slices.IndexFunc(m.sent, is); i >= 0 {
		if ok {
			m.line("land", "t |-> %d", m.sent[i].number)
		}
		m.sent = slices.Delete(m.sent, i, i+1)
	}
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

// fileLines are the lines of a client's steps. Its Txns are lines where they apply.
var fileLines = map[trace.FileStep]string{trace.FileOpening: "opening", trace.FileOpened: "opened", trace.FileReleased: "released",
	trace.FileDrain: "answer", trace.FileDrained: "heard"}

func (m *module) fileStep(r *trace.Record) error {
	ino, session, step := r.Fields[0], r.Fields[1], trace.FileStep(r.Fields[2])
	switch {
	case step == trace.FileSent:
		w := write{session, ino, m.at(r.Fields[3]) - 1}
		m.writing = append(m.writing, w)
		m.sentFrom(w)
	case step == trace.FileWrote, step == trace.FileUnwritten:
		i := slices.IndexFunc(m.writing, func(w write) bool {
			return w.session == session && w.ino == ino && (step == trace.FileUnwritten || w.at == m.at(r.Fields[3])-1)
		})
		if i < 0 {
			return fmt.Errorf("session %d has no write of file %d in flight", session, ino)
		}
		m.line("stored", "n |-> %q, i |-> %d, b |-> %d", node(session), m.file(ino), m.writing[i].at)
		m.writing = slices.Delete(m.writing, i, i+1)
	case step == trace.FileRefused && trace.FileStep(r.Fields[3]) == trace.FileDrain:
		m.line("heard", "n |-> %q, i |-> %d", node(session), m.file(ino))
	case fileLines[step] != "":
		m.line(fileLines[step], "n |-> %q, i |-> %d", node(session), m.file(ino))
	case step == trace.FileFlushed, step == trace.FileBuffered, step == trace.FileAdopted:
		return fmt.Errorf("file step %d has no line", step)
	}
	return nil
}

// sentFrom writes the line of a write sent on no raise. Its node goes by the attributes it read last, so one
// that a purge entry now holds up began before the Txn that put it: its line goes there.
func (m *module) sentFrom(w write) {
	at, f := len(m.out), *m.now[w.ino]
	was := m.was[w.ino]
	for i := len(was) - 1; i >= 0 && f.pending && (w.at >= m.at(f.size) || !f.held(w.at/uint64(len(m.places)))); i-- {
		at, f = was[i].at, was[i].f
	}
	m.line("sent", "n |-> %q, i |-> %d, b |-> %d", node(w.session), m.file(w.ino), w.at)
	l := m.out[len(m.out)-1]
	m.out = slices.Insert(m.out[:len(m.out)-1], at, l)
	if m.owned >= at {
		m.owned++
	}
	for _, ps := range m.was {
		for i := range ps {
			if ps[i].at >= at {
				ps[i].at++
			}
		}
	}
}

func (m *module) step(r *trace.Record, stale map[uint32]bool) error {
	if r.Name == trace.OutFile {
		return m.fileStep(r)
	}
	step, a, b, c := trace.PurgeStep(r.Fields[1]), r.Fields[2], r.Fields[3], r.Fields[4]
	i, n := m.file(r.Fields[0]), node(a)
	// With no session a run has no opens, so its owner's grace periods hold nothing up.
	if len(m.sessions) == 0 && step >= trace.PurgeOwns && step <= trace.PurgeCounted {
		if step == trace.PurgeOwns {
			m.owner, m.term = r.Node, a
		}
		return nil
	}
	switch step {
	case trace.PurgeRun:
		m.run = append(m.run, *r)
	case trace.PurgePunch:
		var fl []string
		for _, s := range m.sessions {
			if v := m.fences[s]; v != 0 && v <= c>>32 {
				fl = append(fl, fmt.Sprintf("%q", node(s)))
			}
		}
		m.punches++
		// A server numbers its punches anew once it restarted.
		for j := range m.sent {
			if p := &m.sent[j]; p.node == r.Node && p.token == b {
				p.token = 0
			}
		}
		m.sent = append(m.sent, punch{m.punches, r.Fields[0], a, c & (1<<32 - 1), b, r.Node})
		m.line("punch", "i |-> %d, c |-> %d, lo |-> %d, t |-> %d, own |-> %s, fl |-> {%s}", i, a>>32,
			m.at(a>>32*core.ChunkSize+a&(1<<32-1)), m.punches, boolTLA(r.Node == m.owner && c&(1<<32-1) == m.term), strings.Join(fl, ", "))
	case trace.PurgePunched:
		if !m.lands || b == 0 {
			m.landed(b != 0, func(p punch) bool { return p.node == r.Node && p.token == a })
		}
	case trace.PurgeLanded:
		m.landed(c != 0, func(p punch) bool { return p.ino == r.Fields[0] && p.at == a && p.incarnation == b })
	case trace.PurgeFresh:
		m.line("fresh", "i |-> %d, c |-> %d", i, a)
	case trace.PurgeWrote:
		m.line("wrote", "i |-> %d, b |-> %d", i, m.at(a)-1)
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
	case trace.PurgeDrain:
		m.line("drain", "i |-> %d, waits |-> %d", i, b)
	case trace.PurgeCounted:
		m.line("counted", "n |-> %q, i |-> %d, mark |-> %d", n, i, m.at(c))
	case trace.PurgeLeft:
		if r.Node == m.owner {
			m.line("left", "n |-> %q, i |-> %d", n, i)
		}
	default:
		return fmt.Errorf("step %d has no line", step)
	}
	return nil
}

// A module is of the pickFiles files the trace did most on, as the purge model's state grows with its files,
// and of their first pickRecords records: what a run's first ones show is a behavior, or not, whatever follows.
const (
	pickFiles   = 3
	pickRecords = 2000
)

// pick is the records of recs a module is of.
func pick(recs []trace.Record) []trace.Record {
	steps := map[uint64]int{}
	var files []uint64
	for _, r := range recs {
		if ino := r.Fields[0]; ino != 0 {
			if steps[ino]++; steps[ino] == 1 {
				files = append(files, ino)
			}
		}
	}
	slices.SortStableFunc(files, func(a, b uint64) int { return cmp.Compare(steps[b], steps[a]) })
	files = append(files[:min(pickFiles, len(files))], 0)
	var out []trace.Record
	var txn *trace.Record
	for i := range recs {
		r := &recs[i]
		if !slices.Contains(files, r.Fields[0]) {
			continue
		}
		step := trace.PurgeStep(r.Fields[1])
		// What a Txn left stays whole.
		if len(out) >= pickRecords && (r.Name != trace.OutPurge || step < trace.PurgeSize || step > trace.PurgeNoEntry) {
			break
		}
		// A Txn on none of the files is no step of them: its record waits for one of a file.
		if r.Name == trace.OutPurge && step == trace.PurgeTxn {
			txn = r
			continue
		}
		if txn != nil && r.Name == trace.OutPurge && r.Fields[0] != 0 {
			out = append(out, *txn)
		}
		txn = nil
		out = append(out, *r)
	}
	return out
}

// data is the data module of recs.
func data(name string, recs []trace.Record) (string, error) {
	var m module
	if err := m.read(recs); err != nil {
		return "", err
	}
	var nodes, files, writers []string
	for _, s := range m.sessions {
		nodes = append(nodes, fmt.Sprintf("%q", node(s)))
	}
	for i := range m.files {
		files = append(files, fmt.Sprint(i+1))
	}
	// A run whose writes are its own, by no session, has a node for each file, which has it open for each write.
	if len(m.sessions) == 0 {
		for i := range m.files {
			writers = append(writers, fmt.Sprintf(`"w%d"`, i+1))
		}
		nodes = writers
	}
	var b strings.Builder
	fmt.Fprintf(&b, "---- MODULE %s ----\nEXTENDS Integers\nLOCAL None == <<>>\n", name)
	fmt.Fprintf(&b, "TInodes == {%s}\nTNodes == {%s}\n", strings.Join(files, ", "), strings.Join(nodes, ", "))
	fmt.Fprintf(&b, "TChunkBlocks == %d\nTChunks == %d\n", len(m.places), m.chunks)
	fmt.Fprintf(&b, "TWriters == <<%s>>\nTMany == %d\n", strings.Join(writers, ", "), len(m.out)+1)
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
	d, err := data(name, pick(recs))
	if err != nil {
		return err
	}
	_, err = os.Stdout.WriteString(d)
	return err
}
