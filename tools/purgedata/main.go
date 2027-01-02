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

// created is a file as its create leaves it, which the spec's files are from the start: a MKNOD's has no chunk.
func created(recs []trace.Record, ino uint64) file {
	f := file{links: 1, end: 1}
	i := slices.IndexFunc(recs, func(r trace.Record) bool {
		return r.Name == trace.OutPurge && r.Fields[0] == ino && trace.PurgeStep(r.Fields[1]) == trace.PurgeAlloc
	})
	if i >= 0 {
		f.end = min(1, recs[i].Fields[2])
	}
	return f
}

// table is the newest session table a replica took: its version, and the newest acknowledged.
type table struct{ version, acked uint64 }

// punch is a punch a purger sent, line punch's number: where to, from which node, and its token there, by which its
// store names it too, though not its answers once the node uses the token anew.
type punch struct {
	number                      int
	ino, at, incarnation, token uint64
	node                        uint32
	reused                      bool
}

// write is a session's write of file ino, its last byte at.
type write struct{ session, ino, at uint64 }

// flight is a write in flight: the bytes of its call from start to end, and in parts its last byte in each chunk that
// a Txn raised for it but the one it ends in, which another raised.
type flight struct {
	write
	start, end uint64
	parts      []uint64
}

// settler is a session's call that has a file settled: the last byte of its write or, no write, of the size it sets.
type settler struct {
	session, last uint64
	write         bool
}

// resize is a session's call, or its commit of writes, that sets the size of file ino.
type resize struct{ session, ino, size uint64 }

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

	// created is how many chunks each file's create allocated.
	created []string

	now    map[uint64]*file
	fences map[uint64]uint64
	tables map[uint32]table
	fenced map[uint64]bool
	acked  map[uint64]bool
	owner  uint32
	term   uint64
	grace  bool
	out    []string
	// run is the run of entries a purger took last, not yet a line, and sent the punches not known to have landed.
	run     []trace.Record
	sent    []punch
	punches int
	// lands says that the run records the landings of punches itself, not by their answers alone.
	lands bool
	// writes are the chunk writes in flight, and was what each file was before each line that changed it.
	writing []flight
	was     map[uint64][]past
	// raised are the records of the writes whose last chunk a Txn just raised the allocation for, and parts the last
	// bytes of others in the chunks one raised for them.
	raised map[int]bool
	parts  map[int][]uint64
	// settlers are, for each file, the calls that sent a settle of it since its last one.
	settlers map[uint64][]settler
	// resized are the sizes the calls of each session set files to.
	resized map[resize]bool
	// resent are the sessions that sent a request's Txn last, by its replay key as PurgeTxn has it, where the key names
	// another: the one that first sent the request, which may be fenced, and the spec's fenced node takes no step.
	// A Txn that the key's own session sent and that applies after this one's is taken for this one's.
	resent map[uint64]uint64
	// handles counts what a session has open of a file: the spec's node opens a file once, and closes it with the last.
	handles map[resize]int
	// commits are the commits of writes sent and unanswered.
	commits []resize
	// zeroed is the lowest byte the runs of each file's pending entry punched from.
	zeroed map[uint64]uint64
	// recs are the records read, wrote the writes sent that no purge has zeroed since, and cut that the lines end at a settle
	// of bytes that the spec's writes, of one byte each, do not have.
	recs  []trace.Record
	wrote []write
	cut   bool
	// owned is the line of the newest owner's start, and freed the files a Txn of an earlier term freed since.
	owned int
	freed []uint64
	// drains are the newest drain of each file that the newest owner began, as FileDrain names it.
	drains map[uint64]uint64
	// txnTerm is the term the Txn at hand was proposed in.
	txnTerm uint64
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
	case fileStep(r, trace.FileSettles):
		return []uint64{r.Fields[3], r.Fields[4] >> 1}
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
	case fileStep(r, trace.FileSent), fileStep(r, trace.FileSettles):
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

// leaves reports whether r is what a Txn left of a file.
func leaves(r *trace.Record) bool {
	return r.Name == trace.OutPurge && r.Fields[1] >= uint64(trace.PurgeSize) && r.Fields[1] <= uint64(trace.PurgeNoEntries)
}

// ranges reports whether r is that a Txn left no entry of a range of files, ino among them.
func ranges(r *trace.Record, ino uint64) bool {
	return r.Name == trace.OutPurge && trace.PurgeStep(r.Fields[1]) == trace.PurgeNoEntries && r.Fields[2] <= ino && ino <= r.Fields[3]
}

// once is recs with each Txn as the first replica to apply it recorded it.
func once(recs []trace.Record) []trace.Record {
	var newest [2]uint64
	stale := map[uint32]bool{}
	var out []trace.Record
	for i := range recs {
		r := &recs[i]
		if r.Name == trace.OutPurge && trace.PurgeStep(r.Fields[1]) == trace.PurgeTxn {
			at := [2]uint64{r.Fields[2], r.Fields[3]}
			if stale[r.Node] = slices.Compare(at[:], newest[:]) <= 0; !stale[r.Node] {
				newest = at
			}
		} else if !leaves(r) {
			out = append(out, *r)
			continue
		}
		if !stale[r.Node] {
			out = append(out, *r)
		}
	}
	return out
}

func fileStep(r *trace.Record, step trace.FileStep) bool {
	return r.Name == trace.OutFile && trace.FileStep(r.Fields[2]) == step
}

func (m *module) read(recs []trace.Record) error {
	recs = once(recs)
	m.recs, m.wrote = recs, nil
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
	m.was, m.raised, m.parts, m.settlers = map[uint64][]past{}, map[int]bool{}, map[int][]uint64{}, map[uint64][]settler{}
	m.resent = map[uint64]uint64{}
	m.zeroed = map[uint64]uint64{}
	m.handles, m.resized, m.drains = map[resize]int{}, map[resize]bool{}, map[uint64]uint64{}
	for _, ino := range m.files {
		f := created(recs, ino)
		m.now[ino], m.created = &f, append(m.created, fmt.Sprint(f.end))
	}
	m.owned = -1
	// dirty says that the Txn at hand named one of the files.
	dirty := false
	was := map[uint64]file{}
	// guessed says that by is of a commit in flight, which a settle's Txn, that leaves the same size, is not.
	by, guessed := uint64(0), false
	flush := func(at int) {
		m.took()
		if !dirty {
			return
		}
		dirty = false
		var fs, settlers []string
		first, up := uint64(0), false
		for _, ino := range m.files {
			f := *m.now[ino]
			fs = append(fs, m.state(&f))
			if raised(was[ino], f) {
				first = m.writes(ino, by, was[ino], f, at)
			}
			up = up || f.size > was[ino].size && m.resized[resize{by, ino, f.size}]
			if f.pending && f.settles && !(was[ino].pending && was[ino].settles) {
				if guessed {
					by = 0
				}
				calls := m.settlers[ino]
				delete(m.settlers, ino)
				for _, s := range calls {
					settlers = append(settlers, fmt.Sprintf("<<%q, %d, %s>>", node(s.session), s.last, boolTLA(s.write)))
				}
				if len(calls) > 0 && !slices.ContainsFunc(calls, func(s settler) bool { return m.explained(ino, f.start, s) }) {
					m.cut = true
					return
				}
			}
			if from, ran := m.zeroed[ino]; ran && was[ino].pending && !f.pending {
				m.wrote = slices.DeleteFunc(m.wrote, func(w write) bool { return w.ino == ino && w.at >= m.at(from) })
				delete(m.zeroed, ino)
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
		m.line("txn", "n |-> %q, f |-> <<%s>>, b |-> %d, up |-> %s, by |-> {%s}", who, strings.Join(fs, ", "), first, boolTLA(up), strings.Join(settlers, ", "))
	}
	for _, ino := range m.files {
		was[ino] = *m.now[ino]
	}
	for i := range recs {
		r := &recs[i]
		if leaves(r) {
			if err := m.left(r); err != nil {
				return fmt.Errorf("record %d: %w", i+1, err)
			}
			if by == 0 && r.Name == trace.OutPurge && trace.PurgeStep(r.Fields[1]) == trace.PurgeSize {
				by = m.committer(r.Fields[0], r.Fields[2])
				guessed = by != 0
			}
			dirty = true
			continue
		}
		if n := len(m.run); n == 0 || r.Name != trace.OutPurge || trace.PurgeStep(r.Fields[1]) != trace.PurgeRun || r.Fields[2] <= m.run[n-1].Fields[2] {
			flush(i)
		}
		if r.Name == trace.OutPurge && trace.PurgeStep(r.Fields[1]) == trace.PurgeTxn {
			guessed = false
			by, m.txnTerm = cmp.Or(m.resent[r.Fields[4]], r.Fields[4]&(1<<32-1)), r.Fields[3]>>32
		}
		if m.raised[i] {
			m.flies(i)
			continue
		}
		if m.cut {
			break
		}
		if err := m.step(i, r); err != nil {
			return fmt.Errorf("record %d: %w", i+1, err)
		}
	}
	if !m.cut {
		flush(len(recs))
	}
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

// flies has the write that record i, a FileSent, sent in flight.
func (m *module) flies(i int) write {
	r := &m.recs[i]
	w := write{r.Fields[1], r.Fields[0], m.byteOf(i)}
	m.writing = append(m.writing, flight{w, r.Fields[4] >> 1, r.Fields[3], m.parts[i]})
	return w
}

// same reports whether records a and b are of a write of the same bytes by one session.
func same(a, b *trace.Record) bool {
	return a.Fields[0] == b.Fields[0] && a.Fields[1] == b.Fields[1] && a.Fields[3] == b.Fields[3] && a.Fields[4]>>1 == b.Fields[4]>>1
}

// byteOf is the spec's byte of the write that record i, a FileSent, sent: its last. One that failed, or never ended,
// as its client crashed, and whose bytes a later settle found has the last byte that it found, as the write that settled them may end
// where it does.
func (m *module) byteOf(i int) uint64 {
	w := &m.recs[i]
	end, settled, failed := w.Fields[3], false, false
	for j := i + 1; j < len(m.recs); j++ {
		r := &m.recs[j]
		if r.Fields[0] != w.Fields[0] {
			continue
		}
		failed = failed || fileStep(r, trace.FileUnwritten) && same(r, w)
		if !failed && fileStep(r, trace.FileWrote) && same(r, w) {
			end = w.Fields[3]
			break
		}
		if stale := r.Fields[4] >> 1; fileStep(r, trace.FileSettles) && stale <= end && (stale-1)/core.ChunkSize == (end-1)/core.ChunkSize && !settled {
			end, settled = stale, true
		}
	}
	b := m.at(end) - 1
	m.wrote = append(m.wrote, write{w.Fields[1], w.Fields[0], b})
	return b
}

// explained reports whether the spec has a byte in the gap that call s looked at before it had file ino settled from
// start on: past its session's own writes, and below its write or up to the size it sets.
func (m *module) explained(ino, start uint64, s settler) bool {
	from := m.at(start)
	for _, w := range m.wrote {
		if w.ino == ino && w.session == s.session {
			from = max(from, w.at+1)
		}
	}
	return slices.ContainsFunc(m.wrote, func(w write) bool {
		return w.ino == ino && w.at >= from && (w.at < s.last || !s.write && w.at == s.last)
	})
}

// committer is the session of a Txn that names none and left file ino at size: a commit of the mount's own, as a last
// close's, keeps no replay record. It is 0 unless the one session with such a commit in flight sent it.
func (m *module) committer(ino, size uint64) uint64 {
	by := uint64(0)
	for _, c := range m.commits {
		if c.ino != ino || c.size != size || c.session == by {
			continue
		}
		if by != 0 {
			return 0
		}
		by = c.session
	}
	return by
}

// writes is the spec's byte of the write that a raise of file ino by a session's Txn was for: the next one in a chunk it
// raised that the session, whose drains wait for such a write, or the run itself, then wrote, or of a write that never came
// the first of the lowest chunk raised. A write that only passes through a chunk raised, as another raised the one it
// ends in, is two of the spec's, whose writes have one byte each: its last there, and its last.
func (m *module) writes(ino, session uint64, old, f file, at int) uint64 {
	for i := at; i < len(m.recs); i++ {
		r := &m.recs[i]
		if r.Fields[0] != ino {
			continue
		}
		if fileStep(r, trace.FileSent) && r.Fields[1] == session && !m.raised[i] {
			end := (r.Fields[3] - 1) / core.ChunkSize
			for c := end + 1; c > r.Fields[4]>>1/core.ChunkSize; c-- {
				switch raised := f.held(c-1) && !old.held(c-1); {
				case raised && c-1 == end:
					m.raised[i] = true
					return m.byteOf(i)
				case raised:
					b := m.at(c*core.ChunkSize) - 1
					m.parts[i] = append(m.parts[i], b)
					m.wrote = append(m.wrote, write{session, ino, b})
					return b
				}
			}
		}
		if fileStep(r, trace.FileDrain) && r.Fields[1] == session {
			break
		}
		if r.Name != trace.OutPurge || len(m.sessions) > 0 {
			continue
		}
		if trace.PurgeStep(r.Fields[1]) == trace.PurgeWrote {
			return m.at(r.Fields[2]) - 1
		}
		if trace.PurgeStep(r.Fields[1]) == trace.PurgeSize {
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

// earlier writes the lines of the punches that landed before the one record n answers, though their answers come later:
// those of an older purger on the same chunk, as the store refuses them after a newer one's.
func (m *module) earlier(n int) {
	i := slices.IndexFunc(m.sent, m.answered(&m.recs[n]))
	if i < 0 {
		return
	}
	p := m.sent[i]
	type number struct {
		node  uint32
		token uint64
	}
	anew := map[number]bool{}
	for j := range m.recs[n+1:] {
		r := &m.recs[n+1+j]
		if r.Name != trace.OutPurge {
			continue
		}
		switch step := trace.PurgeStep(r.Fields[1]); {
		case step == trace.PurgePunch:
			anew[number{r.Node, r.Fields[3]}] = true
		case step == trace.PurgePunched && r.Fields[3] != 0 && !anew[number{r.Node, r.Fields[2]}]:
			is := m.answered(r)
			m.landed(true, func(q punch) bool {
				return is(q) && q.ino == p.ino && q.at>>32 == p.at>>32 && q.incarnation < p.incarnation
			})
		}
	}
}

// answered reports whether r is the answer to a punch.
func (m *module) answered(r *trace.Record) func(punch) bool {
	return func(p punch) bool { return !p.reused && p.node == r.Node && p.token == r.Fields[2] }
}

// counts reports whether the owner may have counted the answer to a drain that record n sent. One refused before keeps
// its node's claims, and the owner asks again.
func (m *module) counts(n int) bool {
	d := &m.recs[n]
	for i := range m.recs[n+1:] {
		r := &m.recs[n+1+i]
		if r.Fields[0] != d.Fields[0] {
			continue
		}
		if r.Name == trace.OutPurge && trace.PurgeStep(r.Fields[1]) == trace.PurgeCounted && r.Fields[2] == d.Fields[1] {
			return true
		}
		if r.Name == trace.OutFile && r.Fields[1] == d.Fields[1] && (fileStep(r, trace.FileDrained) ||
			fileStep(r, trace.FileRefused) && trace.FileStep(r.Fields[3]) == trace.FileDrain) {
			return fileStep(r, trace.FileDrained)
		}
	}
	return true
}

// left takes what a Txn left of a file.
func (m *module) left(r *trace.Record) error {
	for ino, f := range m.now {
		f.pending = f.pending && !ranges(r, ino)
	}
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
		if m.grace && m.txnTerm < m.term && f.there && !f.gone {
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
	trace.FileDrained: "heard"}

func (m *module) fileStep(n int, r *trace.Record) error {
	ino, session, step := r.Fields[0], r.Fields[1], trace.FileStep(r.Fields[2])
	switch {
	case step == trace.FileSent:
		m.sentFrom(m.flies(n))
	case step == trace.FileWrote, step == trace.FileUnwritten:
		i := slices.IndexFunc(m.writing, func(w flight) bool {
			return w.session == session && w.ino == ino && w.start == r.Fields[4]>>1 && w.end == r.Fields[3]
		})
		if i < 0 {
			return fmt.Errorf("session %d has no write of file %d in flight", session, ino)
		}
		for _, b := range append(m.writing[i].parts, m.writing[i].at) {
			m.line("stored", "n |-> %q, i |-> %d, b |-> %d, ok |-> %s", node(session), m.file(ino), b, boolTLA(step == trace.FileWrote))
		}
		m.writing = slices.Delete(m.writing, i, i+1)
	case step == trace.FileDrain && m.counts(n):
		m.line("answer", "n |-> %q, i |-> %d, now |-> %s", node(session), m.file(ino), boolTLA(r.Fields[3] == m.drains[ino]))
	case step == trace.FileReleased && m.handles[resize{session, ino, 0}] > 1:
		m.handles[resize{session, ino, 0}]--
	case fileLines[step] != "":
		switch step {
		case trace.FileOpened:
			m.handles[resize{session, ino, 0}]++
		case trace.FileReleased:
			delete(m.handles, resize{session, ino, 0})
		}
		m.line(fileLines[step], "n |-> %q, i |-> %d", node(session), m.file(ino))
	case step == trace.FileResends:
		m.resent[r.Fields[3]|r.Fields[4]<<32] = session
	case step == trace.FileCommit:
		m.commits = append(m.commits, resize{session, ino, r.Fields[3]})
	case step == trace.FileCommitted, (step == trace.FileRefused || step == trace.FileUnanswered) && trace.FileStep(r.Fields[3]) == trace.FileCommit:
		m.commits = slices.DeleteFunc(m.commits, func(c resize) bool { return c.session == session && c.ino == ino })
	case step == trace.FileResize:
		m.resized[resize{session, ino, r.Fields[3]}] = true
	case step == trace.FileSettles:
		if s := (settler{session, m.at(r.Fields[3]) - 1, r.Fields[4]&1 != 0}); !slices.Contains(m.settlers[ino], s) {
			m.settlers[ino] = append(m.settlers[ino], s)
		}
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
	// What the node took since, a drain's reply or the answer to its open, it had read by then too.
	taken := func(l string) bool {
		of := fmt.Sprintf("n |-> %q, i |-> %d]", node(w.session), m.file(w.ino))
		return l == `[k |-> "heard", `+of || l == `[k |-> "opened", `+of
	}
	last := len(m.out) - 1
	var first, rest []string
	to := make([]int, last)
	for i, l := range m.out[at:last] {
		if taken(l) {
			first = append(first, l)
		} else {
			to[at+i] = len(rest)
			rest = append(rest, l)
		}
	}
	first = append(first, m.out[last])
	m.out = slices.Concat(m.out[:at], first, rest)
	moved := func(i int) int {
		if i < at || i >= last {
			return i
		}
		return at + len(first) + to[i]
	}
	m.owned = moved(m.owned)
	for _, ps := range m.was {
		for i := range ps {
			ps[i].at = moved(ps[i].at)
		}
	}
}

func (m *module) step(n int, r *trace.Record) error {
	if r.Name == trace.OutFile {
		return m.fileStep(n, r)
	}
	step, a, b, c := trace.PurgeStep(r.Fields[1]), r.Fields[2], r.Fields[3], r.Fields[4]
	i, by := m.file(r.Fields[0]), node(a)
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
		if from, ran := m.zeroed[r.Fields[0]]; !ran || c < from {
			m.zeroed[r.Fields[0]] = c
		}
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
				p.reused = true
			}
		}
		m.sent = append(m.sent, punch{m.punches, r.Fields[0], a, c & (1<<32 - 1), b, r.Node, false})
		m.line("punch", "i |-> %d, c |-> %d, lo |-> %d, t |-> %d, own |-> %s, fl |-> {%s}", i, a>>32,
			m.at(a>>32*core.ChunkSize+a&(1<<32-1)), m.punches, boolTLA(r.Node == m.owner && c&(1<<32-1) == m.term), strings.Join(fl, ", "))
	case trace.PurgePunched:
		if !m.lands && b != 0 {
			m.earlier(n)
		}
		if !m.lands || b == 0 {
			m.landed(b != 0, m.answered(r))
		}
	case trace.PurgeStays:
		m.line("stay", "i |-> %d, c |-> %d", i, a)
	case trace.PurgeLanded:
		m.landed(c != 0, func(p punch) bool { return p.ino == r.Fields[0] && p.at == a && p.incarnation == b && p.token == c })
	case trace.PurgeFresh:
		m.line("fresh", "i |-> %d, c |-> %d", i, a)
	case trace.PurgeWrote:
		m.line("wrote", "i |-> %d, b |-> %d", i, m.at(a)-1)
	case trace.PurgeTxn:
	case trace.PurgeBegins:
		m.line("begin", "n |-> %q", by)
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
		clear(m.drains)
		m.line("own", "")
		m.table()
	case trace.PurgeGraceEnds:
		m.line("grace", "")
		m.grace = false
		m.began()
	case trace.PurgeOpen:
		m.line("open", "n |-> %q, i |-> %d, ok |-> %s", by, i, boolTLA(c != 0))
	case trace.PurgeAsks:
		m.line("opening", "n |-> %q, i |-> %d", by, i)
	case trace.PurgeReopen:
		m.line("reopen", "n |-> %q, i |-> %d", by, i)
	case trace.PurgeReclaimed:
		m.line("reclaimed", "n |-> %q, own |-> %s, counted |-> %s", by, boolTLA(b == m.term), boolTLA(c != 0))
	case trace.PurgeClose:
		m.line("close", "n |-> %q, i |-> %d", by, i)
	case trace.PurgeDrain:
		m.drains[r.Fields[0]] = m.term | a<<32
		m.line("drain", "i |-> %d, waits |-> %d", i, b)
	case trace.PurgeCounted:
		m.line("counted", "n |-> %q, i |-> %d, mark |-> %d", by, i, m.at(c))
	case trace.PurgeLeft:
		if r.Node == m.owner {
			m.line("left", "n |-> %q, i |-> %d", by, i)
		}
	default:
		return fmt.Errorf("step %d has no line", step)
	}
	return nil
}

// A module is of the pickFiles files the trace did most on, as the purge model's state grows with its files,
// and of their first pickRecords records, or fewer that need pickBytes bytes of the spec's: what a run's first ones
// show is a behavior, or not, whatever follows.
const (
	pickFiles   = 3
	pickRecords = 2000
	pickBytes   = 400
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
	places, chunks, whole := map[uint64]bool{0: true}, uint64(1), 0
	for i := range recs {
		r := &recs[i]
		step := trace.PurgeStep(r.Fields[1])
		of := func(ino uint64) bool { return ranges(r, ino) }
		if !slices.Contains(files, r.Fields[0]) || r.Name == trace.OutPurge && step == trace.PurgeNoEntries && !slices.ContainsFunc(files, of) {
			continue
		}
		// What a Txn left stays whole.
		if !leaves(r) {
			if whole = len(out); whole >= pickRecords {
				break
			}
		}
		for _, b := range positions(r) {
			places[b%core.ChunkSize] = true
		}
		if chunks = max(chunks, reach(r)); uint64(len(places))*chunks > pickBytes {
			return out[:whole]
		}
		// A Txn on none of the files is no step of them: its record waits for one of a file.
		if r.Name == trace.OutPurge && step == trace.PurgeTxn {
			txn = r
			continue
		}
		if txn != nil && r.Name == trace.OutPurge && (r.Fields[0] != 0 || slices.ContainsFunc(files, of)) {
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
	fmt.Fprintf(&b, "TCreated == <<%s>>\n", strings.Join(m.created, ", "))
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
