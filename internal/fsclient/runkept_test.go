package fsclient

import (
	"maps"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

const invKept = "a daemon that takes over kept write-back buffers tells of no loss its predecessor's state does not name"

// keptRun has an adoption run's daemons that write back keep their buffers in an area each node's holder
// keeps (docs/design/kept-buffers.md), set by kept: a successor takes the entries its predecessor's state counts, so its
// adoption is no fault and loses nothing, but for one in olderOdds, a daemon of the release before, which knows no
// entries. A crash falls between any two things the daemon does to what outlives it: its stores to the
// area, state writes, replies and sends (lightFuse). One run in four has an index of one place, so that some files are not kept.
type keptRun struct {
	kept bool
	// areaPlant is what the areas do wrong, and places their index's bound.
	areaPlant areaPlants
	places    int
	// keptRng draws what only a kept run does, so that every other run's schedule stays as it is.
	keptRng *core.Rand
	keptErr error
	// tookBytes, tookBoth, tookThree and tookSizes count the entries taken with bytes, with those of two chunks or more, of three, and with a size alone, unkeptLost the handles listed as
	// not kept, olders the adoptions by the release before, withdrawn the refusals no daemon lived to take, and
	// burnt the crashes a fuse made, burntStores those at a store to the area.
	tookBytes, tookBoth, tookThree, tookSizes, unkeptLost, olders, withdrawn, burnt, burntStores int
}

const (
	olderOdds = 10
	// keptSeed sets a kept run's own draws apart.
	keptSeed = 0x6b657074
	// clearLag is how long an area planted to clear late takes.
	clearLag = core.Tick(100_000)
)

// keptDaemon is a kept run's part of a daemon: the area its node's holder keeps, whose entries stGen, the
// generation the newest state names, counts; older one of the release before; fuse the points until it dies, 0 for
// none, counting stores alone if storesOnly; dead once it did, made the actions of its pass that went out; and known,
// from its adoption to its first whole pass, the losses it may tell.
type keptDaemon struct {
	mem              *area
	stGen            uint64
	older            bool
	fuse             int
	storesOnly, dead bool
	made             int
	lateAt           core.Tick
	refusals         []refusal
	took             []core.RequestID
	known            *knownLosses
	// entries are those it took.
	entries []Entry
}

// refusal is a flush a device refused at at, told once a state was written after the daemon had the answer.
type refusal struct {
	id   core.RequestID
	ino  uint64
	at   core.Tick
	told bool
}

type knownLosses struct{ files, handles map[uint64]bool }

// areaPlants are the rules of the order of writes a kept area can break by itself, whatever the machine asks for.
type areaPlants struct {
	// answeredFirst makes a pass's stores once its replies are written (neg-answer-before-entry).
	answeredFirst bool
	// clearedLate lets go of bytes, sizes and buffers clearLag late (neg-clear-late-own, -lock, -cut, -close).
	clearedLate bool
	// reusedFirst gives a buffer away before the entry that names it goes (neg-reuse-first).
	reusedFirst bool
	// setInPlace writes an entry over the one before (neg-entry-in-place).
	setInPlace bool
	// sumOverData has an entry's checksum cover the bytes too (neg-sum-over-data).
	sumOverData bool
	// anyGeneration takes the entries of a state that names no generation (neg-no-generation).
	anyGeneration bool
}

// delay has store wait if a plant has the area late, and reports whether so.
func (a *area) delay(store func()) bool {
	if !a.plant.answeredFirst && !a.plant.clearedLate && !a.plant.reusedFirst {
		return false
	}
	a.late = append(a.late, store)
	return true
}

// settle makes the stores that wait.
func (a *area) settle() {
	late, p := a.late, a.plant
	a.late, a.plant = nil, areaPlants{setInPlace: p.setInPlace}
	defer func() { a.plant = p }()
	for _, store := range late {
		store()
	}
}

// put stores e at its place.
func (a *area) put(e *Entry) {
	x, gen := *e, a.gen
	if x.Spans[1].Buf != core.NoBuf {
		a.both++
	}
	was := a.asked[x.Index]
	a.asked[x.Index] = x
	store := func() {
		a.at()
		if a.plant.setInPlace {
			delete(a.entries, x.Index)
			a.at()
		}
		a.entries[x.Index], a.gens[x.Index] = x, gen
		a.sum(x.Index)
		a.made()
	}
	shrinks := x.End < was.End
	for _, s := range was.Spans {
		shrinks = shrinks || s.Buf != core.NoBuf && !slices.ContainsFunc(x.spans(), func(o Span) bool { return o.Base <= s.Base && o.Hi >= s.Hi })
	}
	if (shrinks || a.plant.answeredFirst) && a.delay(store) {
		return
	}
	a.settle()
	store()
}

// end clears the entry at place i.
func (a *area) end(i uint32) {
	delete(a.asked, i)
	store := func() {
		a.at()
		delete(a.entries, i)
		a.free = append(a.free, i)
		a.made()
	}
	if !a.delay(store) {
		store()
	}
}

// sum has the checksum of the entry at place i cover its bytes too, under a plant.
func (a *area) sum(i uint32) {
	if e := a.entries[i]; a.plant.sumOverData && e.Holds() {
		a.sums[i] = a.sumOf(&e)
	}
}

func (a *area) sumOf(e *Entry) (sum uint32) {
	for _, s := range e.spans() {
		sum = sum*31 + core.CRC32C(a.Bytes(s.Buf)[s.Base-s.At:s.Hi-s.At])
	}
	return sum
}

// spans is the bytes e names, each of a buffer.
func (e *Entry) spans() []Span {
	s := e.Spans
	return slices.DeleteFunc(s[:], func(s Span) bool { return s.Buf == core.NoBuf })
}

// summed has every entry's do so, before a pass's answers.
func (a *area) summed() {
	if a.plant.sumOverData {
		a.at()
		for i := range a.entries {
			a.sum(i)
		}
	}
}

// whole reports whether a successor finds e's checksum right.
func (a *area) whole(e *Entry) bool {
	return !a.plant.sumOverData || !e.Holds() || a.sums[e.Index] == a.sumOf(e)
}

// succeed is the area a successor of a's daemon makes of its memory, under the generation gen the newest state names, 0 for
// none, and the entries that count: each buffer taken at its place in a pool of its own, one whose place is taken left as
// an entry with neither bytes nor an end. With no generation it draws one above all before it.
func (a *area) succeed(gen uint64) (*area, []Entry) {
	b := areaIn(a.t, a.mem, a.places)
	b.plant, b.lax, b.last, b.gen, b.taken = a.plant, a.lax, a.last, gen, true
	pool := b.BufPool.(*sim.Pool)
	var es []Entry
	for _, i := range slices.Sorted(maps.Keys(a.entries)) {
		e := a.entries[i]
		if a.gens[i] != gen && !(gen == 0 && a.plant.anyGeneration) {
			continue
		}
		if e.Holds() {
			ok := true
			for j := range e.Spans {
				if s := &e.Spans[j]; ok && s.Size > 0 {
					s.Buf, ok = pool.AllocAt(s.Buf.Slot, int(s.Size))
				}
			}
			if !ok {
				e = Entry{Index: i, Ino: e.Ino}
			}
		}
		b.entries[i], b.asked[i], b.gens[i], b.next = e, e, gen, i
		es = append(es, e)
	}
	for i := uint32(1); i < b.next; i++ {
		if _, ok := b.entries[i]; !ok {
			b.free = append(b.free, i)
		}
	}
	if gen == 0 {
		b.last++
		b.gen = b.last
	}
	return b, es
}

// keeps settles, as the run starts, whether it keeps buffers: with -kept every adoption run that writes back does, with no
// bug planted that needs a crash to lose them.
func (r *fsRun) keeps() {
	r.kept = r.kept || *keptMounts && r.plant == plants{} && r.conform == nil
	r.kept = r.kept && r.adopting && r.writeBack
	if r.places = 1 << 13; r.keptRng.Chance(1, 4) {
		r.places = 1
	}
}

// mountShare is the share of a mount as the daemon sets it.
const mountShare = 32 << 20

// giveArea gives d the grant its WRITEs are buffered under and, in a kept run, the area of its predecessor old, nil for
// none, with the entries old's state counts.
func (r *fsRun) giveArea(d, old *daemon) {
	defer func() {
		share, room := 8<<20, r.room()
		if r.edges {
			share = mountShare
			if r.keptRng.Chance(1, 3) {
				room = min(room, uint64(r.keptRng.Range(3, 9)))
			}
		}
		d.grants = granted(1, room)
		d.g.SetGrants(d.grants, share)
	}()
	switch {
	case r.kept && old != nil && old.mem != nil && r.keptRng.Chance(1, olderOdds):
		d.mem, d.older = old.mem, true
		r.olders++
		return
	case r.kept && old != nil && old.mem != nil:
		var es []Entry
		d.mem, es = old.mem.succeed(old.stGen)
		d.entries = es
		if old.stGen != 0 || len(es) > 0 {
			d.g.ResumeKept(1, es)
			r.withdraw(old, es)
		}
		for _, e := range es {
			if e.Holds() {
				if r.tookBytes++; e.Spans[1].Buf != core.NoBuf {
					r.tookBoth++
				}
				if e.Spans[2].Buf != core.NoBuf {
					r.tookThree++
				}
			} else {
				r.tookSizes++
			}
		}
		if d.kindle(4, 10); len(old.stAppends) > 0 {
			d.kindle(2, 10)
		}
	case *keptMounts || r.kept:
		if r.places == 0 {
			r.places = 1 << 13
		}
		d.mem = newArea(r.t, 16<<20, r.places)
		d.mem.gen, d.mem.last = 1, 1
	default:
		return
	}
	a := d.mem
	a.machine, a.quiet, d.g.cfg.Kept = func() *Machine { return d.g.m }, true, a
	if r.kept {
		a.plant, a.lax, a.point = r.areaPlant, r.areaPlant != areaPlants{} || r.plant != plants{}, func() { d.point(true) }
	} else {
		d.mem = nil
	}
	a.onState = func() {
		if d.given && !d.cutDone {
			d.snapshot()
			d.kindle(8, 3)
		}
	}
}

// loses reports whether d, which takes old's session on, loses what old had buffered: in a run that keeps nothing, where
// either is of the release before, and where the index had no place for a file.
func (d *daemon) loses(old *daemon) bool {
	return !d.r.kept || d.older || old.stGen == 0 || slices.ContainsFunc(old.st, d.notKept)
}

// notKept reports whether the file of h, a handle of the state d took, had writes no entry holds. The state may be older than
// the place in the index the file got since.
func (d *daemon) notKept(h Handle) bool {
	return h.Lost && h.Unkept && !slices.ContainsFunc(d.entries, func(e Entry) bool { return e.Ino == h.Ino })
}

// inherit gives d, in a kept run, the state old left, which its holder goes on keeping until d writes its own.
func (r *fsRun) inherit(d, old *daemon) {
	if !r.kept {
		return
	}
	d.st, d.stLocks, d.stSent, d.stAppends, d.stUnreported = slices.Clone(old.st), slices.Clone(old.stLocks), slices.Clone(old.stSent), slices.Clone(old.stAppends), slices.Clone(old.stUnreported)
	d.stSession, d.stFloor, d.stSleep, d.stGen, d.given = old.stSession, old.stFloor, old.stSleep, old.stGen, true
	blind := old.live != old.stSession || d.older || old.stGen == 0
	r.tg.lostBuffers(r, d.k, func(ino uint64) bool {
		return blind || slices.ContainsFunc(old.st, func(h Handle) bool { return h.Ino == ino && d.notKept(h) })
	})
	if blind || d.loses(old) {
		return
	}
	d.known = &knownLosses{map[uint64]bool{}, map[uint64]bool{}}
	for _, l := range old.stUnreported {
		if l.Fh == 0 {
			d.known.files[l.Ino] = true
		}
	}
	for _, h := range old.st {
		if h.Untold {
			d.known.handles[h.Fh] = true
		}
	}
}

// lostOf is old's state as d reads it: a handle counts as lost if it has an old loss to report or its file was not
// kept, and the first is no new loss of its file.
func (d *daemon) lostOf(old *daemon) ([]Handle, []Unreported) {
	if !d.r.kept || d.older || old.stGen == 0 || d.raised == 0 {
		return old.st, old.stUnreported
	}
	st, lost := slices.Clone(old.st), slices.Clone(old.stUnreported)
	for i := range st {
		h := &st[i]
		if d.notKept(*h) {
			d.r.unkeptLost++
		} else if h.Lost = h.Lost && h.Untold; h.Lost {
			lost = append(lost, Unreported{h.Ino, Told})
		}
	}
	return st, lost
}

// snapshotKept is snapshot for what a kept run's daemon adds, or, of the release before, does not know.
func (d *daemon) snapshotKept() {
	if d.mem == nil {
		return
	}
	d.stGen = d.mem.gen
	if d.older {
		d.stGen = 0
		for i := range d.st {
			h := &d.st[i]
			h.Untold, h.Unkept, h.ODirect, h.Undoes = false, false, false, false
		}
	}
	for i := range d.refusals {
		f := &d.refusals[i]
		f.told = f.told || slices.Contains(d.took, f.id)
	}
}

// lightFuse has d die a few points on: at a store to its area half the time, else at any thing it does to what outlives it; or,
// if it does too little, a while later.
func (d *daemon) lightFuse() {
	r := d.r
	d.cutting, d.fuse, d.storesOnly = true, 1+int(r.keptRng.Below(8)), r.keptRng.Chance(1, 2)
	d.crashAt = r.s.Time() + 1000
	if d.storesOnly {
		d.crashAt += 50_000
	}
}

// kindle lights d's fuse, one time in odds, for at most n points on: where the order of what follows matters most, as after a
// refusal, after a state written in the middle of a step, and as a successor starts.
func (d *daemon) kindle(odds uint64, n int) {
	if r := d.r; r.kept && !d.older && d.fuse == 0 && r.keptRng.Chance(1, odds) {
		d.fuse, d.storesOnly = 1+int(r.keptRng.Below(uint64(n))), r.keptRng.Chance(1, 2)
	}
}

// point ends d, in the middle of what it does, once its fuse is burnt.
func (d *daemon) point(store bool) {
	if d.fuse == 0 || d.storesOnly && !store || d.r.s.Time() >= runFor {
		return
	}
	if d.fuse--; d.fuse == 0 {
		d.r.burnt++
		if store {
			d.r.burntStores++
		}
		panic(crash{})
	}
}

// crashes takes a pass d died in: what it sent before goes out, and its node goes down before the next step.
func (d *daemon) crashes(out *[]core.Action) {
	p := recover()
	if p == nil {
		return
	}
	if _, ok := p.(crash); !ok {
		panic(p)
	}
	d.dead, d.cutting, d.cutDone, d.crashAt = true, true, true, d.r.s.Time()
	d.r.adopt.cuts++
	d.r.tape.Record(0, 0, d.k, "daemon %d dies in the middle of a pass", d.k)
	*out = d.acts[:d.made]
}

// keptFlush is cutFlush for a daemon that keeps its buffers.
func (d *daemon) keptFlush() {
	d.g.Flush(d.ctx, &d.out, d.opener, func() {
		d.point(false)
		d.snapshot()
	}, func(frame []byte) {
		d.point(false)
		d.cutAfter++
		d.reply(frame)
	})
	if d.mem.plant.answeredFirst || d.mem.plant.reusedFirst {
		d.mem.settle()
	}
	d.g.checkKept()
	if _, ok := d.g.Params(); ok && !d.given {
		d.given = true
		d.snapshot()
	}
}

// wholePass ends a pass d lived through, whose state tells of each refusal it took; its first tells of no loss of its own.
func (d *daemon) wholePass() {
	if !d.r.kept || d.mem == nil {
		return
	}
	d.cutAfter = 0
	d.refusals = slices.DeleteFunc(d.refusals, func(f refusal) bool { return slices.Contains(d.took, f.id) })
	d.took = d.took[:0]
	if a := d.mem; a.plant.clearedLate && len(a.late) > 0 {
		if now := d.r.s.Time(); d.lateAt == 0 {
			d.lateAt = now + clearLag
		} else if now >= d.lateAt {
			d.lateAt = 0
			a.settle()
		}
	}
	known := d.known
	if d.known = nil; known == nil || d.r.keptErr != nil || d.g.m == nil {
		return
	}
	for _, l := range d.g.Unreported(nil) {
		if l.Fh == 0 && !known.files[l.Ino] {
			d.r.keptErr = d.r.inodeErrorf(l.Ino, "daemon %d took over at %d and lost writes to inode %#x its predecessor's state says are kept", d.k, d.r.s.Time(), l.Ino)
			return
		}
	}
	for _, h := range d.g.Handles(nil) {
		if h.Untold && !known.handles[h.Fh] {
			d.r.keptErr = d.r.inodeErrorf(h.Ino, "daemon %d took over at %d and fails handle %d of inode %#x for a loss its predecessor's state does not name", d.k, d.r.s.Time(), h.Fh, h.Ino)
			return
		}
	}
	if d.g.m.lostFiles > 0 {
		d.r.keptErr = d.r.inodeErrorf(d.g.m.losses[0].Ino, "daemon %d took over at %d and counts a loss nobody is told of: %+v", d.k, d.r.s.Time(), d.g.m.losses)
	}
}

// refusedFlush notes that a device refused flush id of ino from node d.k, and reports whether it is d's: one its predecessor sent loses
// nothing, as d has the bytes, or told of them as it took over.
func (d *daemon) refusedFlush(id core.RequestID, ino uint64) bool {
	if uint64(id)>>32 != d.g.inc {
		return false
	}
	if d.mem != nil && !d.older {
		d.refusals = append(d.refusals, refusal{id: id, ino: ino, at: d.r.s.Time()})
	}
	return true
}

// refusalTaken notes the refused flush ev answers.
func (d *daemon) refusalTaken(ev *core.Event) {
	if !d.r.kept || ev.Kind != core.EvNetRecv || ev.Peer.Node < devAt(0).Node || ev.Peer.Node >= firstClient {
		return
	}
	var rp chunkstore.Response
	frame, data := chunkstore.Frame(d.ctx.Pool, &ev.Msg)
	if chunkstore.DecodeResponse(frame, data, &rp) == nil && rp.Kind == chunkstore.KindReply && rp.Status == chunkstore.StatusNoSpace {
		d.took = append(d.took, rp.ID)
		d.kindle(4, 4)
	}
}

// withdraw takes back the refusals that old did not live to take: the entry holds the bytes still, no state told of a loss, and
// old's successor sends them again.
func (r *fsRun) withdraw(old *daemon, es []Entry) {
	if old.live != old.stSession {
		return
	}
	for _, f := range old.refusals {
		if f.told || !slices.ContainsFunc(es, func(e Entry) bool { return e.Ino == f.ino && e.Holds() }) {
			continue
		}
		r.withdrawn++
		if i := slices.Index(r.refusedAt[old.k][f.ino], f.at); i >= 0 {
			r.refusedAt[old.k][f.ino] = slices.Delete(r.refusedAt[old.k][f.ino], i, i+1)
			r.refusedRange[old.k][f.ino] = slices.Delete(r.refusedRange[old.k][f.ino], i, i+1)
		}
		if i := slices.Index(r.adopt.lossAt[old.k][f.ino], f.at); i >= 0 {
			r.adopt.lossAt[old.k][f.ino] = slices.Delete(r.adopt.lossAt[old.k][f.ino], i, i+1)
		}
		for _, pr := range old.procs {
			if pr.ino == f.ino && pr.owed == f.at {
				pr.owed = 0
			}
		}
	}
}

// allLost is lostAgain of each of inos.
func (r *fsRun) allLost(k int, inos []uint64) {
	for _, ino := range inos {
		r.lostAgain(k, ino)
	}
}

// diedWrites notes, for the truncate run, that what daemon d had buffered died with it, unless its successor may take it.
func (r *fsRun) diedWrites(d *daemon) {
	if !r.kept || !d.given {
		r.tg.died(d.k, r.s.Time())
	}
}

// lostBuffers is died for the answered writes of daemon k to the files lost names, which its successor did not take; of one the
// kernel split and still sends, a part may be lost.
func (g *truncGhost) lostBuffers(r *fsRun, k int, lost func(ino uint64) bool) {
	for _, w := range g.writes {
		if w.daemon != k || w.died != 0 || !lost(w.ino) {
			continue
		}
		if w.torn = !r.hist.Ops()[w.op].Done; !w.torn {
			w.died = r.s.Time()
			w.lost = w.lost || w.synced == 0
		}
	}
}
