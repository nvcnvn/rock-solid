package fsclient

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

const (
	invAppends = "a read of the log under the lock finds whole and once every append made under the lock and let go of before the lock was granted, and its own"
	invRanges  = "a read of a range in a handle opened after the range's writer closed returns that close's words or a later writer's"
	invCounter = "a read of the counter under the lock returns the last increment let go of before the lock was granted, or a later write"
	invHolders = "no two processes hold the lock of a file at once while both rely on it"
)

// mixProfile is what a process of the mixed run does.
type mixProfile uint8

const (
	// mixAppend opens the log, file a, O_APPEND and, under the lock, appends a record and reads the
	// whole log back.
	mixAppend mixProfile = iota
	// mixRange writes its own range of file b whole and closes, reading others' ranges between;
	// every daemon's second process does too.
	mixRange
	// mixCounter, under the lock of file b, reads the counter at its start and writes it one higher.
	mixCounter
	// mixStopper is a counter stopped up to stopMax before each call while it holds file b open.
	mixStopper
	// mixReader reads the ranges and the counter through a handle it keeps open across commits.
	mixReader
	// mixNeverCloses reads the log through a handle it never closes.
	mixNeverCloses
	mixProfiles
)

const (
	oAppend  = 0o2001
	stopMax  = core.Tick(20_000)
	mixLinge = core.Tick(20_000)
	// rangeLen is each range's length; range j starts at rangeAt(j), past the counter's page.
	rangeLen = 2 * sim.PageSize
	// logCap bounds the log's appends asked for, and so each read of it under the lock: an
	// appender past it reads the log without appending.
	logCap = 64 << 10
)

func rangeAt(j int) int64 { return sim.PageSize * int64(1+2*j) }

// mixRun is the mixed run's state: each daemon's profile, which its first process follows, its
// second writing a range, its third counting and its fourth appending; and, per inode, the closes
// of each range's clean handles, the increments and appends let go of, and every lock hold.
type mixRun struct {
	profile [maxClients]mixProfile
	procs   map[*runProc]*mixProc
	// val is the counter value each increment's write ID wrote.
	val    map[uint64]uint64
	closes map[uint64]map[int][]rangeClose
	// commits are the increments let go of, by their write IDs.
	commits map[uint64][]counted
	appends map[uint64][]appendRec
	holds   []hold
	// letGos are the history indexes of the calls letting go of a lock, an unlock or a holder's
	// close, from their invocation.
	letGos []int
	// logBytes counts the bytes of every append asked for, which bounds the log's size.
	logBytes int
	// appendErr, rangeErr and counterErr are the first breaks of their invariants.
	appendErr, rangeErr, counterErr error
	// appended, ranged and increments count the log reads, range reads and increments checked.
	appended, ranged, increments int
}

type mixProc struct {
	profile mixProfile
	ino     uint64
	// step is where a locked step is: 1 asked the lock, 2 read the counter or appended, 3 wrote it,
	// 4 asked to let go.
	step int
	// bad is set once a call of its handle failed, after which it closes.
	bad, closing bool
	// grant is when its lock was granted, hold its index in holds, while it holds one.
	grant core.Tick
	hold  int
	// v is the counter it read, wid its write of v+1.
	v, wid uint64
	wrote  bool
	rec    appendRec
	// rid is its range handle's write ID, rng its range and written the bytes it wrote of it.
	rid     uint64
	rng     int
	written int64
	// read is the range its last read asked for, -1 for none.
	read     int
	readFrom int64
	readLen  int
}

type rangeClose struct {
	id uint64
	at core.Tick
}

type ownCommitted struct {
	ino      uint64
	from, to core.Tick
}

// seeOwnCommits notes the commits of daemon d's mount's own that began or ended in its pass.
func (r *fsRun) seeOwnCommits(d *daemon) {
	now, cs := r.s.Time(), r.ownCommits[d.k]
	open := func(ino uint64) bool { return d.g.m != nil && d.g.m.committing(ino) }
	for i := range cs {
		if cs[i].to == 0 && !open(cs[i].ino) {
			cs[i].to = now
		}
	}
	if d.g.m != nil {
		for _, o := range d.g.m.ops {
			if ownCommit(o) && !slices.ContainsFunc(cs, func(c ownCommitted) bool { return c.to == 0 && c.ino == o.req.NodeID }) {
				cs = append(cs, ownCommitted{ino: o.req.NodeID, from: now})
			}
		}
	}
	r.ownCommits[d.k] = cs
}

type counted struct {
	at  core.Tick
	wid uint64
}

// appendRec is an append of record id, n bytes of words(id, 0, n), by call op, let go of at at.
type appendRec struct {
	id   uint64
	n    int
	op   int
	at   core.Tick
	full bool
}

type hold struct {
	pr       *runProc
	k        int
	ino      uint64
	from, to core.Tick
}

// newMixRun is the mounts run with three or four daemons, the third and fourth on client-only
// nodes after firstClient, each drawing a profile, as many different as there are daemons.
func newMixRun(t testing.TB, seed uint64, p plants) *fsRun {
	r := newFSRun(t, seed, p)
	r.tape = sim.NewTape(r.s)
	m := &mixRun{procs: map[*runProc]*mixProc{}, val: map[uint64]uint64{}, closes: map[uint64]map[int][]rangeClose{},
		commits: map[uint64][]counted{}, appends: map[uint64][]appendRec{}}
	r.mix = m
	for _, d := range r.ds {
		d.mount.NoGap = false // They booted before the run was mixed.
	}
	n := 3 + int(r.rng.Below(2))
	for k := 2; k < n; k++ {
		r.ds = append(r.ds, nil)
		r.s.AddNode(sim.DefaultClock, nil, func(nd *sim.Node) { r.bootDaemon(nd, k) }).Unlist()
	}
	perm := make([]mixProfile, mixProfiles)
	for i := range perm {
		perm[i] = mixProfile(i)
	}
	for i := len(perm) - 1; i > 0; i-- {
		j := int(r.rng.Below(uint64(i + 1)))
		perm[i], perm[j] = perm[j], perm[i]
	}
	copy(m.profile[:], perm)
	r.inv.Register(invAppends, func() error { return m.appendErr })
	r.inv.Register(invRanges, func() error { return m.rangeErr })
	r.inv.Register(invCounter, func() error { return m.counterErr })
	r.inv.Register(invHolders, r.holdersApart)
	return r
}

func (m *mixRun) proc(pr *runProc) *mixProc {
	s := m.procs[pr]
	if s == nil {
		s = &mixProc{profile: m.profile[pr.d.k], read: -1}
		switch slices.Index(pr.d.procs, pr) {
		case 1:
			s.profile = mixRange
		case 2:
			s.profile = mixCounter
		case 3:
			s.profile = mixAppend
		}
		s.rng = 2*pr.d.k + slices.Index(pr.d.procs, pr)
		m.procs[pr] = s
	}
	return s
}

// mixNext takes in the process's last call, then makes its next one by its profile.
func (pr *runProc) mixNext() {
	r, m, p := pr.d.r, pr.d.r.mix, pr.p
	s := m.proc(pr)
	ops := r.hist.Ops()
	if pr.op < len(ops) && ops[pr.op].Client == pr.client && ops[pr.op].Done {
		r.mixTake(pr, s, pr.op)
	}
	if !pr.open {
		s.letGo(m, r.s.Time())
		if s.closing && s.profile == mixRange && !s.bad && p.Errno == 0 && s.written == rangeLen && !r.closeMayLose(pr) {
			cs := m.closes[s.ino]
			if cs == nil {
				cs = map[int][]rangeClose{}
				m.closes[s.ino] = cs
			}
			cs[s.rng] = append(cs[s.rng], rangeClose{s.rid, ops[pr.op].Complete})
		}
		*s = mixProc{profile: s.profile, rng: s.rng, read: -1}
		pr.mixOpen(s)
		return
	}
	if s.closing {
		return
	}
	if s.bad || pr.untrusted {
		s.bad = true
		pr.mixClose(s)
		return
	}
	switch s.profile {
	case mixAppend, mixCounter, mixStopper:
		pr.lockedStep(s)
	case mixRange:
		switch {
		case s.written < rangeLen:
			n := min(rangeLen-s.written, 8*int64(r.rng.Range(1, 1024)))
			off := rangeAt(s.rng) + s.written
			if s.rid%2 == 1 {
				p.WriteSynced(off, words(s.rid, off, int(n)), sim.PageSize)
			} else {
				p.Write(off, words(s.rid, off, int(n)))
			}
			s.written += n
		case pr.left > 0:
			pr.left--
			pr.rangeRead(s)
		default:
			pr.mixClose(s)
		}
	default:
		if s.profile == mixReader && pr.left == 0 {
			pr.mixClose(s)
			return
		}
		pr.left--
		if s.profile == mixReader {
			pr.rangeRead(s)
			return
		}
		p.Read(8*int64(r.rng.Below(8192)), 8*int(r.rng.Range(1, 1024)))
	}
}

// mixOpen opens the profile's file.
func (pr *runProc) mixOpen(s *mixProc) {
	r := pr.d.r
	file, flags := 1, uint32(2)
	switch s.profile {
	case mixAppend:
		file, flags = 0, oAppend
	case mixNeverCloses:
		file, flags = 0, 0
	case mixReader:
		flags = 0
	}
	f := &r.files[file]
	if f.ino == 0 {
		return
	}
	pr.file, pr.open, pr.left, pr.linger = file, true, int(r.rng.Range(1, 6)), 0
	switch s.profile {
	case mixStopper:
		if r.s.Time() < runFor {
			pr.linger = stopMax
		}
	case mixReader:
		pr.left, pr.linger = int(r.rng.Range(3, 10)), mixLinge
	case mixRange:
		r.ids++
		s.rid, pr.left = r.ids, int(r.rng.Below(3))
	}
	pr.name, pr.openAt = f.name, r.s.Time()
	pr.p.Open(f.name, flags)
}

// forget drops the processes that died with daemon d, a stand-in naming each left in its holds:
// kept, a dead process keeps its daemon and so its node's 64 MiB pool from before the restart.
func (m *mixRun) forget(d *daemon) {
	for _, pr := range d.procs {
		if pr.d != d {
			continue
		}
		delete(m.procs, pr)
		gone := &runProc{client: pr.client}
		for i := range m.holds {
			if m.holds[i].pr == pr {
				m.holds[i].pr = gone
			}
		}
	}
}

func (pr *runProc) mixClose(s *mixProc) {
	r := pr.d.r
	if s.grant != 0 && r.mix.holds[s.hold].to == 0 {
		r.mix.letGos = append(r.mix.letGos, len(r.hist.Ops()))
	}
	s.letGo(r.mix, r.s.Time())
	s.closing, pr.closing = true, true
	pr.p.Close()
}

// letGo ends the process's lock hold, if it has one, at now: its call letting go of the lock, or
// the close that does, or its handle's failure.
func (s *mixProc) letGo(m *mixRun, now core.Tick) {
	if s.grant != 0 && m.holds[s.hold].to == 0 {
		m.holds[s.hold].to = now
	}
}

// rangeRead reads within one range a writer closed before the handle opened, or, one time in
// four or with none closed, the counter.
func (pr *runProc) rangeRead(s *mixProc) {
	r := pr.d.r
	var closed []int
	for j := range 2 * len(r.ds) {
		if cs := r.mix.closes[s.ino][j]; len(cs) > 0 && cs[0].at < pr.openAt {
			closed = append(closed, j)
		}
	}
	if len(closed) == 0 || r.rng.Chance(1, 4) {
		s.read = -1
		pr.p.Read(0, 8)
		return
	}
	s.read = closed[r.rng.Below(uint64(len(closed)))]
	off := 8 * int64(r.rng.Below(rangeLen/8))
	s.readFrom, s.readLen = rangeAt(s.read)+off, 8*int(r.rng.Range(1, uint64(rangeLen-off)/8))
	pr.p.Read(s.readFrom, s.readLen)
}

// lockedStep takes the lock of the open file, then appends a record or reads the counter and
// writes it one higher, then lets go, as many times as left says, then closes.
func (pr *runProc) lockedStep(s *mixProc) {
	r, p := pr.d.r, pr.p
	switch s.step {
	case 0:
		if pr.left == 0 {
			pr.mixClose(s)
			return
		}
		pr.left--
		s.step = 1
		p.Lock(true)
	case 1:
		s.step = 2
		if s.profile == mixAppend && r.mix.logBytes >= logCap {
			s.step = 3
			p.Read(0, 2*r.mix.logBytes+rangeLen)
			return
		}
		if s.profile == mixAppend {
			r.ids++
			s.rec = appendRec{id: r.ids, n: 8 * int(r.rng.Range(1, 64))}
			r.mix.logBytes += s.rec.n
			if r.ids%2 == 0 {
				part := 8 * int(4+r.ids/2%16)
				if r.ids%14 == 0 {
					part = 0
				}
				p.AppendDirect(words(s.rec.id, 0, s.rec.n), part)
				return
			}
			p.Append(words(s.rec.id, 0, s.rec.n))
			return
		}
		p.Read(0, 8)
	case 2:
		s.step = 3
		if s.profile == mixAppend {
			p.Read(0, 2*r.mix.logBytes+rangeLen)
			return
		}
		r.ids++
		s.wid = r.ids
		r.mix.val[r.ids] = s.v + 1
		p.Write(0, words(r.ids, 0, 8))
	case 3:
		s.step = 4
		s.letGo(r.mix, r.s.Time())
		r.mix.letGos = append(r.mix.letGos, len(r.hist.Ops()))
		p.Lock(false)
	case 4:
		s.step, s.grant = 0, 0
		pr.lockedStep(s)
	}
}

// mixTake takes in the process's call i: what it read and wrote, and what a let-go committed.
func (r *fsRun) mixTake(pr *runProc, s *mixProc, i int) {
	m, op := r.mix, r.hist.Ops()[i]
	if op.Input[0]&0xff == sim.FileOpen && op.Output[0] == 0 {
		s.ino = op.Output[1]
	}
	r.tape.Record(s.ino, uint64(pr.client), pr.d.k, "client %d on daemon %d: %s", pr.client, pr.d.k, appendOp(nil, i, op))
	if op.Output[0] != 0 {
		s.bad = true
		return
	}
	switch op.Input[0] & 0xff {
	case sim.FileWrite:
		s.wrote = op.Output[1] == op.Input[2]
	case sim.FileAppend:
		s.rec.op, s.rec.full = i, op.Output[1] == op.Input[2]
	case sim.FileLock:
		if op.Input[1] == 1 {
			s.grant, s.hold = op.Complete, len(m.holds)
			m.holds = append(m.holds, hold{pr: pr, k: pr.d.k, ino: s.ino, from: s.grant})
		}
		// A fault, a refused flush or an adoption listing the handle Lost during the hold may
		// lose its writes, which the handle reports at its next close or fsync: the release lets
		// go all the same. A hold
		// its session may have lost lets go of nothing another holder must see.
		if op.Input[1] != 2 || s.step != 4 || s.bad {
			return
		}
		if r.faulted(pr.d.k, s.grant, op.Complete) || r.lockLost(pr.d.k, s.grant, op.Complete) ||
			within(r.refusedAt[pr.d.k][s.ino], s.grant, op.Complete) || r.adopt.lostOpens[lostOpen{pr.client, pr.openAt}] {
			r.tape.Record(s.ino, uint64(pr.client), pr.d.k, "client %d on daemon %d: its hold from %d lets go of nothing: a fault, a refused flush, a handle adopted Lost, or its session may have lost the lock", pr.client, pr.d.k, s.grant)
			return
		}
		if s.profile == mixAppend && s.rec.full && r.hist.Ops()[s.rec.op].Invoke >= s.grant {
			s.rec.at = op.Complete
			m.appends[s.ino] = append(m.appends[s.ino], s.rec)
		}
		if s.profile != mixAppend && s.wrote {
			m.commits[s.ino] = append(m.commits[s.ino], counted{op.Complete, s.wid})
			m.increments++
		}
	case sim.FileRead:
		switch {
		case s.step == 3 && s.profile == mixAppend:
			r.logRead(pr, s, i)
		case s.step == 2:
			r.counterRead(pr, s, i)
		case s.read >= 0:
			r.rangeChecked(pr, s, i)
		}
	}
}

// counterRead takes the counter a read under the lock found, and checks that it is the last
// increment let go of before the lock's grant or a later write, by write ID: an increment after a
// read excused as stale writes a lower value. A read a fault cut short goes no further, nor one
// whose session may have lost the lock since the grant.
func (r *fsRun) counterRead(pr *runProc, s *mixProc, i int) {
	m, data := r.mix, pr.p.Data
	if len(data) < 8 {
		if r.mayStopShort(i, pr.openAt) {
			s.bad = true
			return
		}
		data = make([]byte, 8)
	}
	w := binary.LittleEndian.Uint64(data)
	v, ok := m.val[w>>32]
	if w != 0 && (!ok || w&(1<<32-1) != 0) {
		if m.counterErr == nil {
			m.counterErr = r.sliced(r.mixFacts(s.ino, pr.openAt, pr.client), r.inodeErrorAt(s.ino, i, "%s\nreads counter word %#x, which no increment wrote", appendOp(nil, i, r.hist.Ops()[i]), w))
		}
		s.bad = true
		return
	}
	s.v = v
	if r.lockLost(pr.d.k, s.grant, r.hist.Ops()[i].Complete) {
		return
	}
	for _, c := range m.commits[s.ino] {
		if c.at < s.grant && c.wid > w>>32 && m.counterErr == nil && !attrsDropped(pr, s.grant) {
			m.counterErr = r.sliced(r.mixFacts(s.ino, min(pr.openAt, c.at), pr.client), r.inodeErrorAt(s.ino, i, "%s\nunder a lock granted at %d reads counter %d of write %d, but write %d's increment to %d was let go of at %d", appendOp(nil, i, r.hist.Ops()[i]), s.grant, v, w>>32, c.wid, m.val[c.wid], c.at))
		}
	}
}

// closeMayLose reports whether pr's close, though it returned 0, may have lost writes of the
// handle it closes, as the mounts run counts them: a fault, a new session of its daemon or a
// refused flush of its file since the open, or an adoption that listed its handle Lost.
func (r *fsRun) closeMayLose(pr *runProc) bool {
	k, now := pr.d.k, r.s.Time()
	return r.faulted(k, pr.openAt, now) || within(r.takes[k], pr.openAt, now) ||
		within(r.refusedAt[k][pr.ino], pr.openAt, now) || r.adopt.lostOpens[lostOpen{pr.client, pr.openAt}]
}

// attrsDropped reports whether pr's kernel discarded an attribute answer pr waited for since from
// that would have changed the size or mtime it holds: one sent before a write of its mount
// completed, or any while a write there ran past the size it held. A read of pr's may then stop at
// the size from before or serve pages from before, a gap of the kernel the daemon cannot close
// (Locks in docs/design/cache-coherence.md).
func attrsDropped(pr *runProc, from core.Tick) bool {
	return pr.p.AttrDrop() >= max(from, 1)
}

// copies counts rec in data, where every record starts at a word: the zeros of an append that was lost and half of the
// word behind them are no record.
func copies(data, rec []byte) (n int) {
	for i := 0; i < len(data); i += 8 {
		if bytes.HasPrefix(data[i:], rec) {
			n++
		}
	}
	return n
}

// logRead checks a read of the whole log under the lock: it holds whole and once every append let
// go of before the lock's grant, and the process's own append in the hold unless an adoption listed
// its handle Lost, the loss its next fsync or close reports. A read a fault may cut
// short goes no further, nor one whose kernel dropped an attribute answer since the grant or whose
// session may have lost the lock since.
func (r *fsRun) logRead(pr *runProc, s *mixProc, i int) {
	m, data := r.mix, pr.p.Data
	if r.lockLost(pr.d.k, s.grant, r.hist.Ops()[i].Complete) {
		return
	}
	want := m.appends[s.ino]
	if s.rec.full && !r.adopt.lostOpens[lostOpen{pr.client, pr.openAt}] {
		want = append(slices.Clip(want), s.rec)
	}
	for _, a := range want {
		n := copies(data, words(a.id, 0, a.n))
		if a.at >= s.grant || n == 1 {
			continue
		}
		if n == 0 && (r.mayStopShort(i, pr.openAt) || attrsDropped(pr, s.grant)) {
			s.bad = true
			return
		}
		if m.appendErr == nil {
			ap := r.hist.Ops()[a.op]
			m.appendErr = r.sliced(r.mixFacts(s.ino, min(pr.openAt, ap.Invoke), pr.client, ap.Client), r.inodeErrorAt(s.ino, i, "%s\nunder a lock granted at %d reads %d bytes of the log, with the whole of record %d's %d bytes %d times:\n%s", appendOp(nil, i, r.hist.Ops()[i]), s.grant, len(data), a.id, a.n, n, appendOp(nil, a.op, ap)))
		}
		return
	}
	m.appended++
}

// rangeChecked checks a read within range s.read against the range's last clean close before the
// read's handle opened: its words are that close's handle's or a later one's, and it stops short
// only under a fault that may cut it. A read after its kernel dropped an attribute answer is not
// checked, nor one beside a page drop (issue #681).
func (r *fsRun) rangeChecked(pr *runProc, s *mixProc, i int) {
	m, op := r.mix, r.hist.Ops()[i]
	cs := m.closes[s.ino][s.read]
	j := len(cs) - 1
	for j >= 0 && cs[j].at >= pr.openAt {
		j--
	}
	if j < 0 || attrsDropped(pr, pr.openAt) || r.hist.BesideDrop(i) {
		return
	}
	m.ranged++
	got, least, zero := op.Output[1], op.Output[2], op.Output[3]
	end := uint64(s.readFrom) + got
	if (got < uint64(s.readLen) && !r.mayStopShort(i, pr.openAt)) || got > 0 && (least < cs[j].id || zero < end) {
		if m.rangeErr == nil {
			m.rangeErr = r.sliced(r.mixFacts(s.ino, min(pr.openAt, cs[j].at), pr.client), r.inodeErrorAt(s.ino, i, "%s\nin a handle opened at %d, after range %d's close at %d by handle %d", appendOp(nil, i, op), pr.openAt, s.read, cs[j].at, cs[j].id))
		}
	}
}

// handSessions hands each up daemon's mount the acknowledged session table t, as its node does,
// which frees the lock keys of the sessions it shows gone, and lets a mount serve that follows one.
func (r *fsRun) handSessions(t *chunkstore.SessionTable) {
	for _, d := range r.ds {
		if !d.n.Up() || d.g == nil || d.g.m == nil {
			continue
		}
		if s := &d.g.m.sessions; d.g.m.sessKnown && s.Version == t.Version && s.Next == t.Next && s.Acked == t.Acked {
			continue
		}
		d.n.Call(d.loop, func(ctx *core.Context, acts []core.Action) []core.Action {
			return d.pass(ctx, acts, func() {
				d.g.SetSessions(t)
				d.g.SetSession(d.ctx, d.g.session, d.left(), &d.out)
			})
		})
	}
}

// seeRefusing notes the windows in which d's mount says it refuses changes, at the end of each of
// d's passes.
func (r *fsRun) seeRefusing(d *daemon) {
	ws := r.refusals[d.k]
	open := len(ws) > 0 && ws[len(ws)-1][1] == 0
	switch says := d.g.Refusing() != ""; {
	case says && !open:
		r.refusals[d.k] = append(ws, [2]core.Tick{r.s.Time(), 0})
	case !says && open:
		ws[len(ws)-1][1] = r.s.Time()
	}
}

// leftUnlocked reports whether op, a write on daemon k, ran while the daemon said it refuses changes
// and a process of its mount still held a lock whose unlock had failed EIO before the daemon took a
// new session: the unlock let go of nothing, so the mount keeps the lock as left until the close.
func (r *fsRun) leftUnlocked(k int, op sim.Op) bool {
	if kind := op.Input[0] & 0xff; r.mix == nil || kind != sim.FileWrite && kind != sim.FileAppend {
		return false
	}
	return slices.ContainsFunc(r.refusals[k], func(w [2]core.Tick) bool {
		return w[0] <= op.Complete && (w[1] == 0 || w[1] >= op.Invoke)
	}) && slices.ContainsFunc(r.ds[k].procs, func(pr *runProc) bool {
		failed := core.Tick(0)
		for _, l := range r.hist.Ops() {
			if l.Client != pr.client || l.Invoke > op.Complete {
				continue
			}
			switch l.Input[0] & 0xff {
			case sim.FileLock:
				failed = 0
				if l.Done && l.Input[1] == 2 && l.Output[0] == uint64(EIO) {
					failed = l.Complete
				}
			case sim.FileClose:
				if l.Done && l.Complete < op.Invoke {
					failed = 0
				}
			}
		}
		return failed != 0 && within(r.takes[k], failed, op.Complete)
	})
}

// lockMoved is when inode ino's lock last moved on: now while a process holds it, else the last
// grant or release, or call of a holder. A lock waits as long as others hold it, and locks promise
// no order, so a mount whose processes hand one among themselves keeps its key from another
// node's waiter (Locks in cache-coherence.md). Outside the mixed run, 0.
func (r *fsRun) lockMoved(ino uint64) core.Tick {
	if r.mix == nil {
		return 0
	}
	var at core.Tick
	held := map[uint32]bool{}
	for _, op := range r.hist.Ops() {
		switch {
		case !op.Done || op.Input[0]>>8 != ino || op.Output[0] != 0:
		case op.Input[0]&0xff == sim.FileLock:
			held[op.Client] = op.Input[1] == 1
			at = max(at, op.Complete)
		case held[op.Client]:
			at = max(at, op.Complete)
		}
	}
	for _, h := range held {
		if h {
			return r.s.Time()
		}
	}
	return at
}

// leftLocked reports whether, in the mixed run, a process of daemon k held a lock its daemon took
// a new session after, and had not let go of it, while call op ran: the mount fails every change
// then, as the process relies on its lock. A lock call returned that its process has not yet taken
// in, as it lingers, counts from its return. So does one that failed EIO at a new session after an
// adoption it ran across, whose state listed the lock, until its process's close, or has yet to return: the predecessor
// granted it, its answer cut by the crash, and the mount keeps it, as the process may have held it
// before the call.
func (r *fsRun) leftLocked(k int, op sim.Op) bool {
	if r.mix == nil {
		return false
	}
	ops := r.hist.Ops()
	return slices.ContainsFunc(r.mix.holds, func(h hold) bool {
		return h.k == k && h.pr.d == r.ds[k] && within(r.takes[k], h.from, op.Complete) && (h.to == 0 || h.to >= op.Invoke)
	}) || slices.ContainsFunc(r.ds[k].procs, func(pr *runProc) bool {
		if pr.op >= len(ops) {
			return false
		}
		l := ops[pr.op]
		return l.Client == pr.client && l.Done && l.Input[0]&0xff == sim.FileLock && l.Input[1] == 1 && l.Output[0] == 0 &&
			r.mix.proc(pr).step == 1 && within(r.takes[k], l.Complete, op.Complete)
	}) || slices.ContainsFunc(r.ds[k].procs, func(pr *runProc) bool { return r.unansweredGrant(pr, op) })
}

// unansweredGrant reports whether process pr's last lock call before op returned failed EIO, or had not returned, at a new
// session its daemon took after an adoption, both while the call ran, the adoption's state listing
// the lock, and the close after it had not returned when op started.
func (r *fsRun) unansweredGrant(pr *runProc, op sim.Op) bool {
	k, failed := pr.d.k, false
	for _, l := range r.hist.Ops() {
		if l.Client != pr.client || l.Invoke > op.Complete {
			continue
		}
		switch l.Input[0] & 0xff {
		case sim.FileLock:
			until := op.Complete
			if l.Done {
				until = min(until, l.Complete)
			}
			failed = l.Input[1] == 1 && (!l.Done || l.Complete > op.Complete || l.Output[0] == uint64(EIO)) &&
				slices.ContainsFunc(r.adopt.all[k], func(a adoption) bool {
					return a.at >= l.Invoke && within(r.takes[k], a.at, until) && slices.ContainsFunc(a.locks, func(h Lock) bool {
						return h.Ino == l.Input[0]>>8 && h.Owner == uint64(pr.client)+1
					})
				})
		case sim.FileClose:
			failed = failed && (!l.Done || l.Complete >= op.Invoke)
		}
	}
	return failed
}

// letGoLost reports whether a commit of inode ino that daemon k's mount made on its own, or, in the
// mixed run, a let-go of ino by a process of k's, an unlock or a close, that ran between from and to,
// or still runs, ran across a fault, which may have failed its commit: the mount lets go all the
// same and tells every handle open on the file, whose next fsync or close then reports the loss. It
// counts a let-go from its call, not from when its process took it in, as a lingering locker may not
// have yet.
func (r *fsRun) letGoLost(k int, ino uint64, from, to core.Tick) bool {
	return slices.ContainsFunc(r.ownCommits[k], func(c ownCommitted) bool {
		end := c.to
		if end == 0 {
			end = r.s.Time()
		}
		return c.ino == ino && c.from <= to && end >= from && within(r.faultAt[k], c.from, end)
	}) || r.mix != nil && slices.ContainsFunc(r.mix.letGos, func(i int) bool {
		op := r.hist.Ops()[i]
		end := op.Complete
		if !op.Done {
			end = r.s.Time()
		}
		return op.Input[0]>>8 == ino && r.nodeOf[op.Client] == k &&
			op.Invoke <= to && end >= from && r.faulted(k, op.Invoke, end)
	})
}

// mixFacts is what a mixed run's failure on inode ino about clients names: their calls on it and
// their daemons' faults, from from.
func (r *fsRun) mixFacts(ino uint64, from core.Tick, clients ...uint32) sim.Facts {
	f := sim.Facts{Inode: ino, From: from, To: r.s.Time()}
	for _, c := range clients {
		f.Sizes = append(f.Sizes, uint64(c))
		if k := r.nodeOf[c]; !slices.Contains(f.Nodes, k) {
			f.Nodes = append(f.Nodes, k)
		}
	}
	return f
}

// lockLost reports whether daemon k's session may have lost its locks between from and to: a new
// session taken, an abort, or a fence whose replicas may not yet refuse the old session, while
// another node's locker frees its key.
func (r *fsRun) lockLost(k int, from, to core.Tick) bool {
	return within(r.takes[k], from, to) || within(r.aborts[k], from, to) ||
		slices.ContainsFunc(r.untaken[k], func(u [2]core.Tick) bool {
			return u[0] <= to && (u[1] == 0 || u[1] >= from)
		})
}

// holdersApart checks that no two holds of one file's lock overlap, but where either holder may
// no longer rely on it: its daemon took a new session or was fenced or went down during the hold,
// or its process died with its daemon (ponytail: a dead process's hold is excused whole, not cut
// at its crash; record crash times if a lock bug hides there).
func (r *fsRun) holdersApart() error {
	m, now := r.mix, r.s.Time()
	relies := func(h hold) (core.Tick, bool) {
		to := h.to
		if to == 0 {
			if h.pr.d != r.ds[h.k] || !h.pr.d.n.Up() {
				return 0, false
			}
			to = now
		}
		if r.lockLost(h.k, h.from, to) {
			return 0, false
		}
		return to, true
	}
	hs := slices.Clone(m.holds)
	slices.SortFunc(hs, func(a, b hold) int { return cmp.Compare(a.from, b.from) })
	for i, a := range hs {
		ato, ok := relies(a)
		if !ok {
			continue
		}
		for _, b := range hs[i+1:] {
			if b.from >= ato {
				break
			}
			if bto, ok := relies(b); ok && b.ino == a.ino && b.pr != a.pr && b.from < bto {
				return r.sliced(r.mixFacts(a.ino, a.from, a.pr.client, b.pr.client), r.inodeErrorf(a.ino, "client %d on daemon %d holds the lock of inode %#x from %d to %d, and client %d on daemon %d from %d to %d", a.pr.client, a.k, a.ino, a.from, ato, b.pr.client, b.k, b.from, bto))
			}
		}
	}
	return nil
}

// The mounts run with three or four daemons, one on a storage node, each drawing a profile per
// seed: an O_APPEND writer of a shared log under the lock, a writer of its own ranges of a shared
// file, a locked counter, a counter stopped while it holds the file, a reader keeping its file
// open across commits, a reader that never closes; every daemon's second process writes a range,
// its third counts and its fourth appends. Under the mounts run's faults, with lease lapses on odd
// seeds, a daemon restart that adopts the mount on one seed in four and write-back on one in three,
// every invariant of that run holds but close-to-open over the whole file, which this run checks per
// range, and none of the four of its own breaks.
func TestTheMixedClientsRunKeepsItsInvariants(t *testing.T) {
	var appended, ranged, increments, holds int
	checked := 0
	run := func(seed uint64) {
		r := newMixRun(t, seed, plants{})
		r.lapsing, r.adopting, r.writeBack = seed%2 == 1, seed%4 == 2, seed%3 == 0
		if err := r.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		appended, ranged, increments, holds = appended+r.mix.appended, ranged+r.mix.ranged, increments+r.mix.increments, holds+len(r.mix.holds)
		if r.mix.ranged >= 20 {
			checked++
		}
	}
	seeds.Run(t, 1, 10, run)
	// About one seed in a hundred has no clean close that a read can be checked against.
	met := seeds.Meet(t, 11, 3, func() bool { return appended >= 1400 && ranged >= 1200 && checked >= 10 && increments >= 1000 }, run)
	t.Logf("%d log reads, %d range reads (20 or more on %d seeds), %d increments checked; %d lock holds", appended, ranged, checked, increments, holds)
	if !met {
		t.Fatal("the run checked too little")
	}
}

// Planted, a bug under each of the run's invariants fails it: a lock key taken without dropping
// the kernel's attributes, so a counter read serves a page from before the last holder's write;
// a mount granting a lock over a conflicting owner of its own; a commit setting the node's own end
// as the size, cutting another node's range; and an O_APPEND write placed at the offset the
// kernel sent, over another node's record. A mount that goes on refusing changes once the holder of a lock
// of the session it left has closed the file fails calls no fault excuses, as does one, writing back, that tells every
// handle of the mount of one file's loss.
func TestPlantedBugsFailTheMixedClientsRun(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	for _, c := range []struct {
		p    plants
		seed uint64
		n    int
		inv  string
	}{
		{plants{lockKeepsAttrs: true}, 0, seeds.For(11, 20), invCounter},
		{plants{lockLocal: true}, 0, seeds.For(28, 30), invHolders},
		{plants{sizeOwn: true}, 0, seeds.For(30, 30), invRanges},
		{plants{appendAtKernel: true}, 0, seeds.For(30, 30), invAppends},
		{plants{piecesApart: true}, 0, seeds.For(30, 30), invAppends},
		{plants{undoCuts: true}, 2, seeds.For(8, 30), invAppends},
		{plants{leftSticks: true}, 0, seeds.For(2, 30), invErrno},
		{plants{lossToAll: true}, 2, seeds.For(57, 60), invErrno},
	} {
		if !seeds.Catch(t, &budget, c.seed, c.n, func(seed uint64) (bool, error) {
			r := newMixRun(t, seed, c.p)
			r.writeBack = c.p.lossToAll
			r.inv.Only(c.inv)
			return breaks(r.run(), c.inv)
		}) {
			t.Errorf("planted %+v: the scan from seed %d broke no %q", c.p, c.seed, c.inv)
		}
	}
}

// A session fenced in the tick its daemon took it holds no lock another node's process must wait
// for: the fence frees its key, so a grant to that process, once the fence is acknowledged, is no
// second holder (issue #372). Two holds that overlap with no fence, or once the daemon took its
// next session, are.
func TestASessionFencedAsItStartsHoldsNoLockApart(t *testing.T) {
	const ino = 0x102
	for _, c := range []struct {
		name                string
		fenced              bool
		next, first, second core.Tick
		apart               bool
	}{
		{"fenced as it starts", true, 0, 110, 150, true},
		{"never fenced", false, 0, 110, 150, false},
		{"under the session after the fenced one", true, 200, 210, 250, false},
	} {
		r := &fsRun{s: sim.New(1, sim.DefaultSettings()), clients: 2, nodeOf: []int{0, 1}, mix: &mixRun{}, reps: [3]*metaRep{{}, {}, {}}}
		r.hist = sim.NewHistory(r.s, 16)
		r.ds = []*daemon{{r: r}, {r: r, k: 1}}
		take := func(at core.Tick) {
			r.s.Advance(at)
			r.endFences(0)
			r.takes[0] = append(r.takes[0], at)
		}
		fence := func() { r.untaken[0] = append(r.untaken[0], [2]core.Tick{r.s.Time(), 0}) }
		r.s.Advance(50)
		fence()
		take(100)
		if c.fenced {
			fence()
		}
		if c.next != 0 {
			take(c.next)
		}
		r.s.Advance(400)
		r.mix.holds = []hold{
			{pr: &runProc{d: r.ds[0], client: 0}, k: 0, ino: ino, from: c.first, to: 300},
			{pr: &runProc{d: r.ds[1], client: 1}, k: 1, ino: ino, from: c.second, to: 350},
		}
		if err := r.holdersApart(); (err == nil) != c.apart {
			t.Errorf("%s: the check finds %v", c.name, err)
		}
	}
}

// A close that lets go of its process's lock across a fault may fail the release's commit, which
// tells every handle open on the file: another process's close on the same daemon then fails EIO
// with no fault while it ran, and the run excuses it as after an unlock's let-go (issue #227).
func TestACloseLettingGoOfTheLockAcrossAFaultExcusesTheFilesOtherCloses(t *testing.T) {
	const ino = 0x1c2
	r := &fsRun{s: sim.New(1, sim.DefaultSettings()), clients: 2, nodeOf: []int{0, 0}, mix: &mixRun{}, reps: [3]*metaRep{{}, {}, {}}}
	r.hist = sim.NewHistory(r.s, 16)
	d := &daemon{r: r}
	r.ds = []*daemon{d}
	call := func(client uint32, in [sim.OpWords]uint64, errno int32) sim.Op {
		r.s.Advance(r.s.Time() + 10)
		i := r.hist.Invoke(client, in)
		r.s.Advance(r.s.Time() + 10)
		r.hist.Complete(i, [sim.OpWords]uint64{uint64(errno)})
		return r.hist.Ops()[i]
	}
	other := &runProc{d: d, p: &sim.Process{}, client: 1, open: true, ino: ino, openAt: r.s.Time()}
	call(0, [sim.OpWords]uint64{sim.FileLock | ino<<8, 1}, 0)
	r.faultAt[0] = append(r.faultAt[0], r.s.Time()+10)
	r.mix.letGos = append(r.mix.letGos, len(r.hist.Ops()))
	call(0, [sim.OpWords]uint64{sim.FileClose | ino<<8}, int32(EIO))
	if c := call(1, [sim.OpWords]uint64{sim.FileClose | ino<<8}, int32(EIO)); !r.excused(other, c, int32(EIO)) {
		t.Error("a close failing EIO after another process's close let go of the file's lock across a fault was not excused")
	}
}

// A successor's settle of its predecessor's lock commits the file in no call of a process: a close
// failing EIO after a fault ran beside that commit is excused, and one after a fault past its end,
// or after an adoption alone, is not.
func TestASettlesCommitAcrossAFaultExcusesTheFilesCloses(t *testing.T) {
	const ino = 0x1c2
	for _, c := range []struct {
		faultAt, to core.Tick
		excused     bool
	}{{25, 30, true}, {35, 30, false}, {0, 30, false}} {
		r := &fsRun{s: sim.New(1, sim.DefaultSettings()), clients: 1, nodeOf: []int{0}, mix: &mixRun{}, reps: [3]*metaRep{{}, {}, {}}}
		r.hist = sim.NewHistory(r.s, 16)
		r.ds = []*daemon{{r: r}}
		r.adopt.resumed[0] = []core.Tick{20}
		if c.faultAt != 0 {
			r.faultAt[0] = []core.Tick{c.faultAt}
		}
		r.ownCommits[0] = []ownCommitted{{ino: ino, from: 20, to: c.to}}
		pr := &runProc{d: r.ds[0], p: &sim.Process{}, open: true, ino: ino, openAt: 10}
		r.s.Advance(40)
		i := r.hist.Invoke(0, [sim.OpWords]uint64{sim.FileClose | ino<<8})
		r.s.Advance(50)
		r.hist.Complete(i, [sim.OpWords]uint64{uint64(EIO)})
		if got := r.excused(pr, r.hist.Ops()[i], int32(EIO)); got != c.excused {
			t.Errorf("a fault at %d beside a settle's commit from 20 to %d: excused %v, want %v", c.faultAt, c.to, got, c.excused)
		}
	}
}

// A log that holds a record once holds it once beside a lost append's zeros, whatever word follows them, and one that holds it
// twice holds it twice.
func TestALostAppendsZerosAreNoCopyOfARecord(t *testing.T) {
	rec, zeros, next := words(51, 0, 8), make([]byte, 16), words(58, 51*8, 8)
	if n := copies(slices.Concat(rec, zeros, next), rec); n != 1 {
		t.Errorf("a log with the record once holds it %d times", n)
	}
	if n := copies(slices.Concat(rec, zeros, next, rec), rec); n != 2 {
		t.Errorf("a log with the record twice holds it %d times", n)
	}
}
