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
	invAppends = "a read of the log under the lock finds whole every append made under the lock and let go of before the lock was granted, and its own"
	invRanges  = "a read of a range in a handle opened after the range's writer closed returns that close's words or a later writer's"
	invCounter = "a read of the counter under the lock returns every increment let go of before the lock was granted"
	invHolders = "no two processes hold the lock of a file at once while both rely on it"
)

// mixProfile is what a process of the mixed run does.
type mixProfile uint8

const (
	// mixAppend opens the log, file a, O_APPEND and, under the lock, appends a record and reads the
	// whole log back.
	mixAppend mixProfile = iota
	// mixRange writes its own range of file b whole and closes, reading others' ranges between.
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
)

func rangeAt(j int) int64 { return sim.PageSize * int64(1+2*j) }

// mixRun is the mixed run's state: each daemon's profile, which its first two processes follow,
// its third counting and its fourth appending; and, per inode, the closes of each range's clean
// handles, the increments and appends let go of, and every lock hold.
type mixRun struct {
	profile [maxClients]mixProfile
	procs   map[*runProc]*mixProc
	// val is the counter value each increment's write ID wrote.
	val     map[uint64]uint64
	closes  map[uint64]map[int][]rangeClose
	commits map[uint64][]counted
	appends map[uint64][]appendRec
	holds   []hold
	// logBytes counts the bytes of every append asked for, which bounds the log's size.
	logBytes int
	// appendErr, rangeErr and counterErr are the first breaks of their invariants.
	appendErr, rangeErr, counterErr error
	// appended, ranged and increments count the appends, range reads and increments checked.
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
	v     uint64
	wrote bool
	rec   appendRec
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

type counted struct {
	at core.Tick
	v  uint64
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
	m := &mixRun{procs: map[*runProc]*mixProc{}, val: map[uint64]uint64{}, closes: map[uint64]map[int][]rangeClose{},
		commits: map[uint64][]counted{}, appends: map[uint64][]appendRec{}}
	r.mix = m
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
		if s.closing && s.profile == mixRange && !s.bad && p.Errno == 0 && s.written == rangeLen && !within(r.takes[pr.d.k], pr.openAt, r.s.Time()) {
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
			p.Write(off, words(s.rid, off, int(n)))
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

func (pr *runProc) mixClose(s *mixProc) {
	s.letGo(pr.d.r.mix, pr.d.r.s.Time())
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

// rangeRead reads within one range, or, one time in four, the counter.
func (pr *runProc) rangeRead(s *mixProc) {
	r := pr.d.r
	if r.rng.Chance(1, 4) {
		s.read = -1
		pr.p.Read(0, 8)
		return
	}
	s.read = int(r.rng.Below(uint64(2 * len(r.ds))))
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
		if s.profile == mixAppend {
			r.ids++
			s.rec = appendRec{id: r.ids, n: 8 * int(r.rng.Range(1, 1024))}
			r.mix.logBytes += s.rec.n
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
		r.mix.val[r.ids] = s.v + 1
		p.Write(0, words(r.ids, 0, 8))
	case 3:
		s.step = 4
		s.letGo(r.mix, r.s.Time())
		p.Lock(false)
	case 4:
		s.step, s.grant = 0, 0
		pr.lockedStep(s)
	}
}

// mixTake takes in the process's call i: what it read and wrote, and what a let-go committed.
func (r *fsRun) mixTake(pr *runProc, s *mixProc, i int) {
	m, op := r.mix, r.hist.Ops()[i]
	if op.Output[0] != 0 {
		s.bad = true
		return
	}
	switch op.Input[0] & 0xff {
	case sim.FileOpen:
		s.ino = op.Output[1]
	case sim.FileWrite:
		s.wrote = op.Output[1] == op.Input[2]
	case sim.FileAppend:
		s.rec.op, s.rec.full = i, op.Output[1] == op.Input[2]
	case sim.FileLock:
		if op.Input[1] == 1 {
			s.grant, s.hold = op.Complete, len(m.holds)
			m.holds = append(m.holds, hold{pr: pr, k: pr.d.k, ino: s.ino, from: s.grant})
		}
		if op.Input[1] != 2 || s.step != 4 || s.bad {
			return
		}
		if s.profile == mixAppend && s.rec.full {
			s.rec.at = op.Complete
			m.appends[s.ino] = append(m.appends[s.ino], s.rec)
		}
		if s.profile != mixAppend && s.wrote {
			m.commits[s.ino] = append(m.commits[s.ino], counted{op.Complete, s.v + 1})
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

// counterRead takes the counter a read under the lock found, and checks it against every
// increment let go of before the lock's grant. A read a fault cut short goes no further.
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
			m.counterErr = r.inodeErrorAt(s.ino, i, "%s\nreads counter word %#x, which no increment wrote", appendOp(nil, i, r.hist.Ops()[i]), w)
		}
		s.bad = true
		return
	}
	s.v = v
	for _, c := range m.commits[s.ino] {
		if c.at < s.grant && c.v > v && m.counterErr == nil && !sizeHeld(pr, s.ino, s.grant) {
			m.counterErr = r.inodeErrorAt(s.ino, i, "%s\nunder a lock granted at %d reads counter %d, but an increment to %d was let go of at %d", appendOp(nil, i, r.hist.Ops()[i]), s.grant, v, c.v, c.at)
		}
	}
}

// sizeHeld reports whether pr's kernel discarded an attribute answer for inode ino since from,
// a write on its mount running past the size it held (FUSE_I_SIZE_UNSTABLE), so a read of pr's
// may stop at the size from before (ponytail: a drop after the read, before its check, counts
// too; record each drop if a bug hides there).
func sizeHeld(pr *runProc, ino uint64, from core.Tick) bool {
	return pr.d.mount.UnstableDrop(ino) >= max(from, 1)
}

// logRead checks a read of the whole log under the lock: it holds whole every append let go of
// before the lock's grant, and the process's own append in the hold. A read a fault may cut short
// goes no further.
func (r *fsRun) logRead(pr *runProc, s *mixProc, i int) {
	m, data := r.mix, pr.p.Data
	want := m.appends[s.ino]
	if s.rec.full {
		want = append(slices.Clip(want), s.rec)
	}
	for _, a := range want {
		if a.at >= s.grant || bytes.Contains(data, words(a.id, 0, a.n)) {
			continue
		}
		if r.mayStopShort(i, pr.openAt) {
			s.bad = true
			return
		}
		if m.appendErr == nil {
			m.appendErr = r.inodeErrorAt(s.ino, i, "%s\nunder a lock granted at %d reads %d bytes of the log, without the whole of record %d's %d bytes:\n%s", appendOp(nil, i, r.hist.Ops()[i]), s.grant, len(data), a.id, a.n, appendOp(nil, a.op, r.hist.Ops()[a.op]))
		}
		return
	}
	m.appended++
}

// rangeChecked checks a read within range s.read against the range's last clean close before the
// read's handle opened: its words are that close's handle's or a later one's, and it stops short
// only under a fault that may cut it or while its kernel holds an unstable size.
func (r *fsRun) rangeChecked(pr *runProc, s *mixProc, i int) {
	m, op := r.mix, r.hist.Ops()[i]
	cs := m.closes[s.ino][s.read]
	j := len(cs) - 1
	for j >= 0 && cs[j].at >= pr.openAt {
		j--
	}
	if j < 0 {
		return
	}
	m.ranged++
	got, least, zero := op.Output[1], op.Output[2], op.Output[3]
	end := uint64(s.readFrom) + got
	if (got < uint64(s.readLen) && !r.mayStopShort(i, pr.openAt) && !sizeHeld(pr, s.ino, pr.openAt)) || got > 0 && (least < cs[j].id || zero < end) {
		if m.rangeErr == nil {
			m.rangeErr = r.inodeErrorAt(s.ino, i, "%s\nin a handle opened at %d, after range %d's close at %d by handle %d", appendOp(nil, i, op), pr.openAt, s.read, cs[j].at, cs[j].id)
		}
	}
}

// handSessions hands each up daemon's mount the acknowledged session table t, as its node does,
// which frees the lock keys of the sessions it shows gone.
func (r *fsRun) handSessions(t *chunkstore.SessionTable) {
	for _, d := range r.ds {
		if !d.n.Up() || d.g == nil || d.g.m == nil {
			continue
		}
		if s := &d.g.m.sessions; d.g.m.sessKnown && s.Version == t.Version && s.Next == t.Next && s.Acked == t.Acked {
			continue
		}
		d.n.Call(d.loop, func(ctx *core.Context, acts []core.Action) []core.Action {
			return d.pass(ctx, acts, func() { d.g.SetSessions(t) })
		})
	}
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
// in, as it lingers, counts from its return.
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
		if within(r.takes[h.k], h.from, to) || within(r.aborts[h.k], h.from, to) || slices.ContainsFunc(r.untaken[h.k], func(u [2]core.Tick) bool { return u[0] <= to && (u[1] == 0 || u[1] >= h.from) }) {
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
				return r.inodeErrorf(a.ino, "client %d on daemon %d holds the lock of inode %#x from %d to %d, and client %d on daemon %d from %d to %d", a.pr.client, a.k, a.ino, a.from, ato, b.pr.client, b.k, b.from, bto)
			}
		}
	}
	return nil
}

// The mounts run with three or four daemons, one on a storage node, each drawing a profile per
// seed: an O_APPEND writer of a shared log under the lock, a writer of its own ranges of a shared
// file, a locked counter, a counter stopped while it holds the file, a reader keeping its file
// open across commits, a reader that never closes; every daemon's third process counts and its
// fourth appends. Under the mounts run's faults every invariant of that run holds but close-to-open
// over the whole file, which this run checks per range, and none of the four of its own breaks.
func TestTheMixedClientsRunKeepsItsInvariants(t *testing.T) {
	var appended, ranged, increments, holds int
	seeds.Run(t, 1, 10, func(seed uint64) {
		r := newMixRun(t, seed, plants{})
		if err := r.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		appended, ranged, increments, holds = appended+r.mix.appended, ranged+r.mix.ranged, increments+r.mix.increments, holds+len(r.mix.holds)
	})
	t.Logf("%d appends, %d range reads, %d increments checked; %d lock holds", appended, ranged, increments, holds)
	if seeds.Default() && (appended < 10 || ranged < 10 || increments < 10) {
		t.Fatalf("%d appends, %d range reads, %d increments checked", appended, ranged, increments)
	}
}

// Planted, a bug under each of the run's invariants fails it: a lock key taken without dropping
// the kernel's attributes, so a counter read serves a page from before the last holder's write;
// a mount granting a lock over a conflicting owner of its own; and a commit setting the node's own
// end as the size, cutting another node's range.
func TestPlantedBugsFailTheMixedClientsRun(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	for _, c := range []struct {
		p    plants
		seed uint64
		n    int
		inv  string
	}{
		{plants{lockKeepsAttrs: true}, 0, seeds.For(30, 59), invCounter},
		{plants{lockLocal: true}, 0, seeds.For(30, 59), invHolders},
		{plants{sizeOwn: true}, 0, seeds.For(30, 59), invRanges},
	} {
		if !seeds.Catch(t, &budget, c.seed, c.n, func(seed uint64) (bool, error) {
			r := newMixRun(t, seed, c.p)
			r.inv.Only(c.inv)
			return breaks(r.run(), c.inv)
		}) {
			t.Errorf("planted %+v: the scan from seed %d broke no %q", c.p, c.seed, c.inv)
		}
	}
}
