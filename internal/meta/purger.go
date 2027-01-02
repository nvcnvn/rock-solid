package meta

import (
	"bytes"
	"encoding/binary"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// The purger is docs/design/freeing-space.md and models/purge's Scan, PurgeSend, PunchLand,
// RecordProgress, RemoveRun and CrashPurger: a Server runs one for each group whose leader it
// serves, which works through the purge lists of the group's slots.

const (
	// PurgeWindow is how many punches of one entry a purger has in flight.
	PurgeWindow = 16
	// PurgeProgress is how many chunks of a long entry a purger punches between two records of
	// its progress.
	PurgeProgress = 256
	// PurgeRun is the most entries of one slot's purge list a purger takes in one run, which its
	// removal Txn checks one by one.
	PurgeRun = 256
	// PurgeIdle is how long a purger that found nothing to do, or failed a punch or a Txn, waits
	// before it reads the purge lists again; a wake cuts the wait short unless a punch failed.
	PurgeIdle = core.Tick(100_000)
	// purgeSeeks bounds the slots one call looks at, so a group of many slots does not stall its loop.
	purgeSeeks = 64
)

// PurgePunch is a punch a purger asks its host to send, under Token: chunk Index of a volume's
// inode in Pool, its volume's record's, zeroed from byte Off of the chunk to its end, which
// deletes the chunk when Off is 0. It carries the purger's chunkstore.PurgerSession, its Raft
// term as the incarnation, and as its Floor the acknowledged session-table version the server holds.
// Again says that the purger left its entry before: its host then need not send it once it left one before it.
type PurgePunch struct {
	Token, Session, Incarnation, Floor uint64
	Pool                               core.PoolID
	Volume                             uint32
	Inode                              uint64
	Index, Off                         uint32
	Again                              bool
}

// purger is a group's purger in term: the run of entries it read and their volume's pool, the
// entry at it punches, the punches of it sent since the entry's start, the tokens of those in
// flight, and the Txn it waits on. pending is the entries its last scan found, drained or not, in the slots it read up to the one
// that gave a run, a long entry it went on past included, and moved when it last found
// none, recorded progress or removed a run, progressed that one happened since. failed abandons the
// run once its punches are in; idle is when it may read the lists again, from cursor; woken, that an
// entry was added or a drain answered since its pass began, which then goes on from the lists' start
// rather than wait; refused, that a punch of its last run failed, whose wait no wake cuts short;
// from, where the next scan of the cursor's slot starts, past the long entry that just had its turn or what the last run read;
// wrote, the entry its last record of progress wrote, until a run with it is removed, and others, that a wake came or a run of other
// entries started since; hints, the slots a wake named, which a scan reads before the pass, hinted,
// that the last scan's run came from them, so the next goes on with the pass, and hkey the keys a
// hint's read spans. passAt is when the pass from the lists' start began, passSlots the slots it
// read so far and passLast the purge list of the last, which a run that stops in a long list reads
// again without a new count; lastSlots and lastPass are the slots the last whole pass read and how long it took.
// leaving is set once a punch of the entry it is at was not answered in time (PunchLeft), why naming the first
// such chunk, and left holds the entries it left on the list for that (purgerleft.go); again, that it left the
// entry it is at before, and alone, that its placement group answered then, so its first punch goes alone. answered
// is set by a PurgeAgain while leaving. most is the entries its next run may have, PurgeRun when 0.
type purger struct {
	group, term uint64
	run         []runEntry
	pool        core.PoolID
	at          int
	step        uint64
	flight      []purgeFlight
	txn         uint64
	pending     uint32
	moved       core.Tick
	progressed  bool
	failed      bool
	idle        core.Tick
	woken       bool
	refused     bool
	cursor      []byte
	from        []byte
	wrote       runEntry
	others      bool
	hints       []purgeHint
	hinted      bool
	hkey        []byte
	passAt      core.Tick
	passSlots   uint32
	passLast    []byte
	lastSlots   uint32
	lastPass    core.Tick
	most        int
	leaving     bool
	answered    bool
	again       bool
	alone       bool
	why         leftPurge
	// left are the entries left for a chunk, unread the ones that do not decode; both are sorted.
	left, unread []leftPurge
}

// purgeFlight is a punch of an entry in flight: its token, and its place among the entry's.
type purgeFlight struct{ token, step uint64 }

// purgeHint is a slot of volume whose purge list a Txn just put an entry in, or whose file's drain
// a mount just answered.
type purgeHint struct {
	volume uint32
	slot   uint64
}

// purgeHints bounds the slots a purger remembers to read first; a wake past it waits for the pass.
const purgeHints = 64

// runEntry is a purge entry of a run: its key, the entry as the purger last read or wrote it, and
// what of it the purger punches, all but the bytes a settle spares. apart says that an entry between
// it and the one before stays on the list, so the run's removal spares what lies between them.
type runEntry struct {
	key   []byte
	read  Purge
	work  Purge
	apart bool
}

// purgePlants are bugs a test plants: progress recorded while punches before it are in flight
// (neg-progress-before-punch), punches that carry no term (neg-purger-no-term), punches sent once
// the lease lapsed (neg-purger-no-lease), a run removed without its checks
// (neg-unchecked-removal), a first punch that leaves the rest of its partial block
// (neg-skip-partial-block), an entry run before the file's drain ended (neg-no-drain), punches
// that name no session-table floor (neg-punch-no-floor), a removed run that forgets the record of
// progress of its first entry alone (neg-forget-first-only), a settle run as a cut
// (neg-settle-ignores-marks), and a run's removal that takes the entries it left too
// (neg-skip-removed); truncAtChunk is FS's, for the runs that build truncates.
type purgePlants struct {
	progressBeforePunch, noTerm, noLease, uncheckedRemoval, skipPartialBlock, noDrain, noFloor, forgetFirstOnly, ignoreMarks, removeLeft, truncAtChunk bool
}

// PlantNoDrain plants neg-no-drain, for the runs of other packages that build a server.
func (sv *Server) PlantNoDrain() { sv.pplant.noDrain = true }

// Purge runs the purger of s's group, if s leads it, proposing its Txns on s as Serve does into
// out, appends to acts the asks to drain the files whose drains its pass started, rather than
// leave them to the next Free, and to dst the punches it sends, which its host hands Punched once
// answered. Its host calls it after each call into s or the server. It reads the lists and sends only while s
// may serve a lease read, so a newer term's purger starts only once every punch of this one left,
// and once the server holds a session table fetched in the term.
func (sv *Server) Purge(ctx *core.Context, s *Shard, out *Output, acts []core.Action, dst []PurgePunch) ([]core.Action, []PurgePunch) {
	dst = sv.purge(ctx, s, func(t *Txn, token uint64) error { return s.submit(ctx, t, token, out) }, dst)
	return sv.drainNow(ctx, s, acts), dst
}

// PurgeRound is Purge for a, a replica on the round driver, appending its actions to acts; one
// not started yet sends nothing.
func (sv *Server) PurgeRound(ctx *core.Context, a *RoundShard, acts []core.Action, dst []PurgePunch) ([]core.Action, []PurgePunch) {
	if a == nil || a.Err() != nil || a.Shard() == nil {
		return acts, dst
	}
	dst = sv.purge(ctx, a.Shard(), func(t *Txn, token uint64) (err error) {
		acts, err = a.submit(ctx, t, token, acts)
		return err
	}, dst)
	return sv.drainNow(ctx, a.Shard(), acts), dst
}

// drainNow appends the asks of s's drains not yet asked, which a scan of the purger may have just
// started: each costs an extension that waits for its file's purge the wait until the next Free.
func (sv *Server) drainNow(ctx *core.Context, s *Shard, acts []core.Action) []core.Action {
	if o := sv.reg.own(s); o != nil {
		acts = sv.reg.drainAsks(ctx.Now, o, waited{}, sv.Recall, sv.unread, acts, ctx.Pool)
	}
	return acts
}

func (sv *Server) purge(ctx *core.Context, s *Shard, submit func(*Txn, uint64) error, dst []PurgePunch) []PurgePunch {
	i := slices.IndexFunc(sv.purgers, func(p purger) bool { return p.group == s.group })
	if !s.serving() {
		if i >= 0 {
			sv.purgers = slices.Delete(sv.purgers, i, i+1)
		}
		return dst
	}
	if i < 0 {
		i = len(sv.purgers)
		sv.purgers = append(sv.purgers, purger{group: s.group, term: s.raft.Term(), moved: ctx.Now})
	}
	p := &sv.purgers[i]
	if t := s.raft.Term(); p.term != t {
		*p = purger{group: s.group, term: t, run: p.run[:0], flight: p.flight[:0], cursor: p.cursor, moved: ctx.Now,
			passAt: p.passAt, passSlots: p.passSlots, passLast: p.passLast, lastSlots: p.lastSlots, lastPass: p.lastPass}
	}
	if p.progressed {
		p.moved, p.progressed = ctx.Now, false
	}
	if p.txn != 0 {
		return dst
	}
	if p.failed {
		if len(p.flight) == 0 {
			p.run, p.failed = p.run[:0], false
			if !p.woken || p.refused {
				p.idle = ctx.Now + PurgeIdle
			}
		}
		return dst
	}
	// An entry may exist because an earlier term's owner acted on an acknowledgment that counted a
	// store marked down; a session table fetched in this term acknowledges at least that version.
	if o := sv.reg.own(s); (o == nil || o.ask != 0) && !sv.pplant.noFloor {
		return dst
	}
	lease := s.raft.LeaseRead(ctx)
	if len(p.run) == 0 && (ctx.Now < p.idle || !lease || !sv.scanPurges(ctx, s, p)) || !lease && !sv.pplant.noLease {
		return dst
	}
	for p.at < len(p.run) {
		e := &p.run[p.at]
		if p.leaving {
			if len(p.flight) > 0 {
				return dst
			}
			if p.why.step >= uint64(sv.window) || p.why.step > 0 && p.again {
				p.step, p.why.step = p.why.step, 0
				sv.purgeTxn(ctx, submit, p, true)
				return dst
			}
			sv.reg.trace.note(purgeInode(e.key), trace.PurgeStays, uint64(p.why.chunk), 0, 0)
			p.leave(ctx.Now, sv.remember)
			continue
		}
		if p.step == e.work.Count() {
			if len(p.flight) > 0 {
				return dst
			}
			p.at, p.step = p.at+1, 0
			continue
		}
		if p.step > 0 && p.step%sv.every == 0 && (len(p.flight) == 0 || sv.pplant.progressBeforePunch) {
			sv.purgeTxn(ctx, submit, p, true)
			return dst
		}
		if len(p.flight) == sv.window || p.step > 0 && p.step%sv.every == 0 {
			return dst
		}
		if p.step == 0 {
			var j int
			j, p.again = p.leftAt(entryAt(e.key))
			p.alone = p.again && p.left[j].why != LeftSilent
		} else if p.alone && len(p.flight) > 0 && p.flight[0].step == 0 {
			return dst
		}
		c := e.work.Chunk(p.step)
		off := uint32(0)
		if c == e.work.Start/core.ChunkSize {
			off = uint32(e.work.Start % core.ChunkSize)
			if sv.pplant.skipPartialBlock {
				off = (off + core.BlockSize - 1) / core.BlockSize * core.BlockSize
			}
		}
		sv.next++
		k := decodePurgeKey(e.key)
		pp := PurgePunch{Token: ServerToken | sv.next, Session: chunkstore.PurgerSession(s.group), Incarnation: p.term, Pool: p.pool,
			Volume: k.volume, Inode: purgeInode(e.key), Index: uint32(c), Off: off, Again: p.again}
		if sv.pplant.noTerm {
			pp.Incarnation = 1
		}
		if !sv.pplant.noFloor {
			pp.Floor = sv.reg.sess.Acked
		}
		sv.reg.trace.note(pp.Inode, trace.PurgePunch, uint64(pp.Index)<<32|uint64(pp.Off), pp.Token, pp.Floor<<32|pp.Incarnation)
		dst = append(dst, pp)
		p.flight = append(p.flight, purgeFlight{pp.Token, p.step})
		p.step++
	}
	if len(p.flight) == 0 && len(p.run) > 0 {
		sv.purgeTxn(ctx, submit, p, false)
	}
	return dst
}

// wake has group's purger read the lists now: a Txn put a purge entry, a mount answered a drain or a fence ended the wait for one.
// Waiting PurgeIdle would hold an extension that waits for the purge that long.
func (sv *Server) wake(group uint64) {
	for i := range sv.purgers {
		if p := &sv.purgers[i]; p.group == group {
			if !p.refused {
				p.idle = 0
			}
			p.woken, p.others = true, true
		}
	}
}

// hint is wake for at's group, which has the purger read at's slot first: finding it on a pass
// over the slots takes one seek per slot of the group with any key, which is one per directory.
func (sv *Server) hint(at inodeAt) {
	h := purgeHint{at.volume, at.inode >> SeqBits << SeqBits}
	for i := range sv.purgers {
		if p := &sv.purgers[i]; p.group == at.group && len(p.hints) < purgeHints && !slices.Contains(p.hints, h) {
			p.hints = append(p.hints, h)
		}
	}
	sv.wake(at.group)
}

// Punched takes the answer to the purger punch sent under token: one not answered OK abandons the
// run it is of, which the purger reads again after PurgeIdle.
func (sv *Server) Punched(token uint64, ok bool) {
	for i := range sv.purgers {
		p := &sv.purgers[i]
		if j := p.inFlight(token); j >= 0 {
			p.flight = slices.Delete(p.flight, j, j+1)
			p.failed, p.refused = p.failed || !ok, p.refused || !ok
			sv.reg.trace.note(0, trace.PurgePunched, token, bit(ok), 0)
			return
		}
	}
}

// purgeTxn proposes, through submit, p's record of its progress through the entry it punches, which checks
// that the entry still holds what p read and moves its start to the first chunk not yet punched,
// or else the removal of p's run, which checks each entry, and that each gap between two is empty or,
// where an entry stays, lies outside the ranges removed: two ops an entry however many stay.
func (sv *Server) purgeTxn(ctx *core.Context, submit func(*Txn, uint64) error, p *purger, progress bool) {
	t := &sv.pt
	t.Ops, sv.pbuf = t.Ops[:0], sv.pbuf[:0]
	val := func(e Purge) []byte {
		n := len(sv.pbuf)
		sv.pbuf = AppendPurge(sv.pbuf, e)
		return sv.pbuf[n:len(sv.pbuf):len(sv.pbuf)]
	}
	sv.pbuf = slices.Grow(sv.pbuf, (len(p.run)+1)*(PurgeHoleBytes+1))
	if progress {
		e := &p.run[p.at]
		t.Ops = append(t.Ops, Check(e.key, val(e.read), false),
			Put(e.key, val(e.work.From(p.step))))
	} else {
		for i, e := range p.run {
			if sv.pplant.uncheckedRemoval {
				break
			}
			t.Ops = append(t.Ops, Check(e.key, val(e.read), false))
			if i > 0 && !e.apart {
				t.Ops = append(t.Ops, CheckEmpty(after(p.run[i-1].key), e.key, false))
			}
		}
		first := 0
		for i := range p.run {
			if last := i == len(p.run)-1; last || p.run[i+1].apart && !sv.pplant.removeLeft {
				t.Ops = append(t.Ops, DeleteRange(p.run[first].key, after(p.run[i].key)))
				first = i + 1
			}
		}
	}
	sv.next++
	token := ServerToken | sv.next
	if err := submit(t, token); err != nil {
		p.run, p.idle = p.run[:0], ctx.Now+PurgeIdle
		return
	}
	p.txn = token
	sv.pending = append(sv.pending, purgeTxn{token: token, group: p.group, term: p.term, progress: progress})
}

// purgeTxn is a purger's Txn awaiting its answer.
type purgeTxn struct {
	token, group, term uint64
	progress           bool
}

// purgeAnswered takes the answer to a purger's Txn: a recorded progress ends the run, the scan
// going on from the entry after its long one, unless the entry recorded the last progress and
// neither a wake nor another run came since, when it punches on; a removed run sends the purger back to the lists,
// and a Txn that failed or failed a check abandons the run, as the entries it read changed. A run whose removal failed
// its check is followed by ones of half as many entries, down to one, until a removal goes through: entries added all
// the while would otherwise fall into a gap of every run and hold it up for good.
func (sv *Server) purgeAnswered(a *Answer) bool {
	i := slices.IndexFunc(sv.pending, func(t purgeTxn) bool { return t.token == a.Token })
	if i < 0 {
		return false
	}
	t := sv.pending[i]
	sv.pending = slices.Delete(sv.pending, i, i+1)
	j := slices.IndexFunc(sv.purgers, func(p purger) bool { return p.group == t.group && p.term == t.term && p.txn == t.token })
	if j < 0 {
		return true
	}
	p := &sv.purgers[j]
	p.txn = 0
	switch {
	case a.Err != nil || a.Result.FailedCheck >= 0:
		p.failed = true
		if a.Err == nil && !t.progress {
			p.most = max(len(p.run)/2, 1)
		}
	case t.progress:
		e := &p.run[p.at]
		again := bytes.Equal(e.key, p.wrote.key) && !p.others
		e.work = e.work.From(p.step)
		e.read, p.step, p.progressed = e.work, 0, true
		p.wrote = runEntry{key: append(p.wrote.key[:0], e.key...), read: e.read}
		if p.leaving {
			break
		}
		if !again {
			k := decodePurgeKey(e.key)
			p.from, p.cursor = append(p.from[:0], after(e.key)...), appendFSHead(p.cursor[:0], k.volume, k.inode)
			p.run, p.woken, p.others = p.run[:0], true, false
		}
	default:
		gone := p.run
		if sv.pplant.forgetFirstOnly {
			gone = gone[:1]
		}
		if slices.ContainsFunc(gone, func(e runEntry) bool { return bytes.Equal(e.key, p.wrote.key) }) {
			p.wrote.key = p.wrote.key[:0]
		}
		for _, e := range p.run {
			p.left = dropLeft(p.left, entryAt(e.key))
		}
		p.run, p.pending = p.run[:0], 0
		p.progressed = true
		if p.most *= 2; p.most >= PurgeRun {
			p.most = 0
		}
	}
	return true
}

// PurgerPass is the slots the last whole pass of group's purger read and how long it took, 0 before one ended.
func (sv *Server) PurgerPass(group uint64) (slots uint32, took core.Tick) {
	if i := slices.IndexFunc(sv.purgers, func(p purger) bool { return p.group == group }); i >= 0 {
		return sv.purgers[i].lastSlots, sv.purgers[i].lastPass
	}
	return 0, 0
}

// PurgerState is the state of the purger of group, which a replica that leads it runs: whether
// one runs, how many entries its last scan found (purger's pending), and how long it has gone
// without finding none, recording progress or removing a run while some are.
func (sv *Server) PurgerState(ctx *core.Context, group uint64) (running bool, pending uint32, stalled core.Tick) {
	i := slices.IndexFunc(sv.purgers, func(p purger) bool { return p.group == group })
	if i < 0 {
		return false, 0, 0
	}
	if p := &sv.purgers[i]; p.pending > 0 {
		return true, p.pending, ctx.Now - min(p.moved, ctx.Now)
	}
	return true, 0, 0
}

// DrainWait is the wait of a purge entry's drain on one mount: its session, that session's node, 0
// when the session table lists none, the file, how long the drain has run, whether the table shows the
// session fenced, so the drain waits for that to be acknowledged, and whether the mount
// last said that a write of the file is still in flight, to Chunk of Pool, 0 when its volume has
// no record.
type DrainWait struct {
	Session  uint64
	Node     uint32
	Volume   uint32
	Inode    uint64
	For      core.Tick
	Fenced   bool
	Flushing bool
	Chunk    uint32
	Pool     core.PoolID
}

// LongestDrain is the oldest drain of s's files that still waits, on the first mount it waits
// on, one silent before one that said its writes are in flight; false when none waits.
func (sv *Server) LongestDrain(ctx *core.Context, s *Shard) (DrainWait, bool) {
	g := &sv.reg
	var old *drain
	for i := range g.drains {
		if d := &g.drains[i]; d.at.group == s.group && len(d.wait) > 0 && d.since != 0 && (old == nil || d.since < old.since) {
			old = d
		}
	}
	if old == nil {
		return DrainWait{}, false
	}
	w := &old.wait[max(0, slices.IndexFunc(old.wait, func(w awaited) bool { return !w.flushing }))]
	x := DrainWait{Session: w.session, Volume: old.at.volume, Inode: old.at.inode, For: ctx.Now - min(old.since, ctx.Now), Fenced: !g.holds(w.session), Flushing: w.flushing, Chunk: w.chunk}
	if w.flushing {
		x.Pool = sv.poolOf(s, x.Volume)
	}
	if j := slices.Index(g.sess.Live, w.session); j >= 0 {
		x.Node = g.sess.Nodes[j]
	}
	return x, true
}

// scanPurges reads into p's run the first entries of a slot a wake named (scanHints), unless the
// last run came from one, or else of the next slot of s's group, from p's cursor, whose purge list
// has any, and reports whether it found one: turns alternate, so a stream of wakes never starves the
// pass, which is what gives every entry its turn; the end of a pass over the slots
// waits PurgeIdle, unless the purger was woken since. A slot whose list has more, past this read or the long entry it stopped before, stays the
// cursor's, and the next scan goes on after what this one took. An entry that does not decode is counted in BadPurges and kept, as is one whose file's drain has not
// ended, and one the purger left for now: the run goes on past it. A long
// entry, of more chunks than one record of progress covers, runs only first in its run and yields
// its run at a record (purgeAnswered) unless no other work came since its last, so that other
// files' purges, which their extensions wait for, never queue behind all of it: the scan goes on
// past it in its slot, counting it pending, and through the other slots, before its next turn. An
// entry as the purger's last record of progress left it was drained before its first punch. A volume
// with no record in s is passed over whole and counted in BadPurges, since its entries name no pool.
func (sv *Server) scanPurges(ctx *core.Context, s *Shard, p *purger) bool {
	p.at, p.step, p.refused, p.leaving, p.pending = 0, 0, false, false, 0
	if !p.hinted {
		if run, err := sv.scanHints(ctx.Now, s, p); run || err {
			if p.hinted = run; run {
				sv.traceRun(p)
			}
			return run
		}
	}
	p.hinted = false
	end := []byte{SpaceFS + 1}
	for range purgeSeeks {
		if len(p.cursor) == 0 {
			p.cursor = append(p.cursor, SpaceFS)
			p.passAt, p.passSlots, p.passLast = ctx.Now, 0, p.passLast[:0]
		}
		if s.Scan(p.cursor, end, 1, &sv.scan) != nil {
			return false
		}
		if len(sv.scan.KVs) == 0 || len(sv.scan.KVs[0].Key) < fsHead {
			p.cursor = p.cursor[:0]
			p.lastSlots, p.lastPass = p.passSlots, ctx.Now-p.passAt
			p.forget()
			if !p.woken {
				p.idle = ctx.Now + PurgeIdle
				if p.pending == 0 {
					p.moved = ctx.Now
				}
				return false
			}
			p.woken, p.pending = false, 0
			continue
		}
		k := decodePurgeKey(sv.scan.KVs[0].Key)
		if p.pool = sv.poolOf(s, k.volume); p.pool == 0 {
			sv.BadPurges++
			if k.volume == 1<<32-1 {
				p.cursor = append(p.cursor[:0], SpaceFS+1)
			} else {
				p.cursor = appendFSHead(p.cursor[:0], k.volume+1, 0)
			}
			continue
		}
		slot := k.inode >> SeqBits << SeqBits
		lo := appendSlotTag(nil, k.volume, slot, SlotPurge)
		if !bytes.Equal(lo, p.passLast) {
			p.passSlots, p.passLast = p.passSlots+1, append(p.passLast[:0], lo...)
		}
		hi := appendSlotTag(nil, k.volume, slot, SlotPurge+1)
		start := lo
		if bytes.Compare(p.from, lo) > 0 {
			start = p.from
			if n := len(p.wrote.key); n > 0 && len(start) == n+1 && bytes.Equal(start[:n], p.wrote.key) {
				p.pending++
			}
		}
		p.from = p.from[:0]
		if s.Scan(start, hi, PurgeRun, &sv.scan) != nil {
			return false
		}
		read := sv.takeRun(ctx.Now, s, p, k.volume, len(lo), false)
		switch next := slot + 1<<SeqBits; {
		case len(read) > 0 && (sv.scan.More || !bytes.Equal(read, sv.scan.KVs[len(sv.scan.KVs)-1].Key)):
			p.from = append(p.from, after(read)...)
			p.cursor = appendFSHead(p.cursor[:0], k.volume, slot)
		case next != 0:
			p.cursor = appendFSHead(p.cursor[:0], k.volume, next)
		case k.volume != 1<<32-1:
			p.cursor = appendFSHead(p.cursor[:0], k.volume+1, 0)
		default:
			p.cursor = append(p.cursor[:0], SpaceFS+1)
		}
		if len(p.run) > 0 {
			sv.traceRun(p)
			p.others = p.others || !bytes.Equal(p.run[0].key, p.wrote.key)
			return true
		}
	}
	return false
}

// scanHints reads into p's run the first entries of the slots a wake named that it may run, a long
// entry's aside, as a pass over the slots gives that its turns, and reports whether it found one,
// or that a read failed. A slot that gave a run is named again, as more of its list may wait behind
// the entry the run stopped at; one that gives none is forgotten.
func (sv *Server) scanHints(now core.Tick, s *Shard, p *purger) (run, failed bool) {
	for len(p.hints) > 0 {
		h := p.hints[0]
		p.hints = slices.Delete(p.hints, 0, 1)
		if p.pool = sv.poolOf(s, h.volume); p.pool == 0 {
			continue
		}
		p.hkey = appendSlotTag(appendSlotTag(p.hkey[:0], h.volume, h.slot, SlotPurge), h.volume, h.slot, SlotPurge+1)
		lo, hi := p.hkey[:len(p.hkey)/2], p.hkey[len(p.hkey)/2:]
		if s.Scan(lo, hi, PurgeRun, &sv.scan) != nil {
			return false, true
		}
		if sv.takeRun(now, s, p, h.volume, len(lo), true); len(p.run) > 0 {
			p.hints = append(p.hints, h)
			return true, false
		}
	}
	return false, false
}

// takeRun appends to p's run the entries of sv.scan, a read of one slot's purge list in volume
// whose keys are head bytes and an inode long, that it may run now, up to a long one after the
// first or as many as p.most, asking no drain of an entry it stops before, as the answer would be used up, and returns the
// key it read up to; hinted leaves out a long entry, and BadPurges, which the pass counts.
func (sv *Server) takeRun(now core.Tick, s *Shard, p *purger, volume uint32, head int, hinted bool) (read []byte) {
	stays := false
	for _, kv := range sv.scan.KVs {
		e, err := DecodePurge(kv.Value)
		if err != nil || len(kv.Key) != head+8 {
			if !hinted {
				sv.BadPurges++
			}
			if len(kv.Key) == head+8 {
				p.cannotRead(now, entryAt(kv.Key))
			}
			stays, read = true, kv.Key
			continue
		}
		p.unread = dropLeft(p.unread, entryAt(kv.Key))
		p.pending++
		wrote := e == p.wrote.read && bytes.Equal(kv.Key, p.wrote.key)
		long := e.Count() > sv.every
		if hinted && long || p.waits(now, entryAt(kv.Key)) {
			stays, read = true, kv.Key
			continue
		}
		if len(p.run) > 0 && (long || len(p.run) == p.most) {
			p.woken = true
			break
		}
		mark, drained := uint64(0), wrote
		if !drained {
			mark, drained = sv.reg.drained(s, inodeAt{s.group, volume, binary.BigEndian.Uint64(kv.Key[head:])}, e)
			drained = drained || sv.pplant.noDrain
		}
		if !drained {
			stays, read = true, kv.Key
			continue
		}
		work := e
		if e.Settles && !sv.pplant.ignoreMarks {
			work = e.past(mark)
		}
		p.run = append(p.run, runEntry{key: slices.Clone(kv.Key), read: e, work: work, apart: stays})
		stays, read = false, kv.Key
	}
	return read
}

// poolOf is the pool of volume's record in s, 0 if s holds none.
func (sv *Server) poolOf(s *Shard, volume uint32) core.PoolID {
	key, err := AppendKey(nil, &Key{Space: SpaceVolume, Volume: volume, Tag: VolumeRecord})
	if err != nil || s.Scan(key, after(key), 1, &sv.scan) != nil || len(sv.scan.KVs) == 0 {
		return 0
	}
	r, err := DecodeVolume(sv.scan.KVs[0].Value)
	if err != nil {
		return 0
	}
	return r.Pool
}

// fsHead is the length of an fs/ key's space, volume and inode.
const fsHead = 13

type purgeKeyAt struct {
	volume uint32
	inode  uint64
}

func decodePurgeKey(k []byte) purgeKeyAt {
	return purgeKeyAt{binary.BigEndian.Uint32(k[1:]), binary.BigEndian.Uint64(k[5:])}
}

func appendFSHead(dst []byte, volume uint32, inode uint64) []byte {
	return binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint32(append(dst, SpaceFS), volume), inode)
}

func appendSlotTag(dst []byte, volume uint32, slot uint64, tag byte) []byte {
	return append(appendFSHead(dst, volume, slot), tag)
}

// purgeInode is the inode purge key k names.
func purgeInode(k []byte) uint64 { return binary.BigEndian.Uint64(k[len(k)-8:]) }

// after is the least key above k.
func after(k []byte) []byte { return append(k[:len(k):len(k)], 0) }
