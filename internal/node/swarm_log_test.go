package node

import (
	"encoding/binary"
	"fmt"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

const (
	swarmLogName   = "log"
	swarmHandName  = "hand"
	swarmRec       = 64
	swarmLogBehind = 4
)

// logProc is a process's place in the log job. It takes the log's lock, reads the log's tail before
// its append, after it or both, and lets go by an unlock or by its close.
type logProc struct {
	// granted is when it was granted the lock it holds, id the record it appends in the hold, lost set once a
	// call of the hold failed, letGo while its let-go is under way and quick for a hold with no read, let go of by an unlock.
	granted core.Tick
	id      uint64
	lost    bool
	letGo   bool
	quick   bool
	from    int
}

const (
	logOpen = iota
	logLock
	logFirst
	logAppend
	logLast
	logLetGo
)

// logOf is the log the process appends to: the log job's, or the hand-on job's.
func (p *swarmProc) logOf() *swarmLog {
	if p.job == jobHand {
		return &p.w.hand
	}
	return &p.w.log
}

func (p *swarmProc) logNext() {
	w, l, lg := p.w, &p.log, p.logOf()
	if p.p.Fh() == 0 {
		if w.draining {
			p.closed = true
			return
		}
		p.step, p.failed = logLock, false
		p.p.Open(p.fileName(), flagsAppend)
		return
	}
	if l.granted == 0 && p.step != logLock {
		p.step = logLock
	}
	if !p.lockKnown() {
		return
	}
	switch p.step {
	case logLock:
		if w.draining || p.failed || p.job == jobLog && p.rng.Chance(1, 8) {
			p.p.Close()
			return
		}
		p.step = logFirst
		p.p.Lock(true)
	case logFirst:
		p.step = logAppend
		if p.job == jobHand && !l.quick || p.job == jobLog && p.rng.Chance(1, 2) {
			p.readLog()
			return
		}
		fallthrough
	case logAppend:
		p.step = logLast
		if p.trusted() {
			l.id = lg.append(p)
			p.p.Append(recordBytes(l.id))
			return
		}
		fallthrough
	case logLast:
		p.step = logLetGo
		if !l.quick && p.rng.Chance(1, 2) {
			p.readLog()
			return
		}
		fallthrough
	case logLetGo:
		l.letGo = true
		if lg.holder == p {
			lg.holder = nil
		}
		closes := uint64(2)
		if p.job == jobHand {
			closes = 3
		}
		if !l.quick && p.rng.Chance(closes, 4) {
			p.p.Close()
		} else {
			p.p.Lock(false)
		}
	}
}

// lockKnown reports that the process's daemon knows the lock the process relies on, and fails the run if not.
func (p *swarmProc) lockKnown() bool {
	l := &p.log
	if l.granted == 0 || l.letGo || !p.trusted() || slices.ContainsFunc(p.m.g.Locks(nil), func(k fsclient.Lock) bool { return k.Owner == uint64(p.client)+1 }) {
		return true
	}
	p.w.fail(fmt.Errorf("client %d holds the lock of %s since %d, and the daemon of mount %d, adopted %d times, knows no lock of it", p.client, p.fileName(), l.granted, p.m.k, p.m.adoptions))
	return false
}

// swarmLock is the lock of a file a job shares: the process that relies on it and the last one that did.
type swarmLock struct {
	holder, last *swarmProc
}

// grant takes p's lock, op, granted: no other process may rely on it.
func (k *swarmLock) grant(p *swarmProc, op sim.Op) {
	w, l := p.w, &p.log
	*l, p.quick = logProc{granted: op.Complete, quick: p.quick}, false
	if !p.trusted() {
		l.lost = true
		return
	}
	w.locks++
	if h := k.holder; h != nil && h != p && h.trusted() {
		w.fail(fmt.Errorf("client %d on mount %d is granted the lock of %s at %d, which client %d on mount %d holds since %d", p.client, p.m.k, p.fileName(), op.Complete, h.client, h.m.k, h.log.granted))
		return
	}
	if k.last != nil && k.last.m != p.m {
		w.handed++
		if p.job == jobHand {
			w.handOns++
		}
	}
	k.holder, k.last = p, p
}

// trusted reports whether the process relies on its lock: no call of the hold failed, its mount held
// one session since the grant, and no daemon died with a write of its handle.
func (p *swarmProc) trusted() bool {
	return !p.log.lost && !p.m.lost[p.fh] && p.m.relies(p.log.granted)
}

func (p *swarmProc) readLog() {
	lg := p.logOf()
	p.log.from = max(len(lg.done)-swarmLogBehind, 0)
	p.p.Read(int64(p.log.from*swarmRec), (len(lg.done)-p.log.from+len(lg.pend)+4)*swarmRec)
}

func (p *swarmProc) logTook(op sim.Op) {
	w, l := p.w, &p.log
	lg := p.logOf()
	kind := op.Input[0] & 0xff
	if op.Output[0] != 0 {
		l.lost, p.failed = true, true
	}
	lg.heard(p, kind, op.Output[0] == 0)
	switch {
	case kind == sim.FileLock && op.Input[1] == 1:
		if op.Output[0] != 0 {
			p.step = logLock
			return
		}
		lg.grant(p, op)
	case kind == sim.FileRead && p.trusted():
		if p.p.AttrDrop() >= l.granted {
			w.dropped++
			l.lost = true
			return
		}
		if err := lg.read(l.from, p.p.Data, l.id, p.m.k); err != nil {
			w.fail(fmt.Errorf("client %d on mount %d, holding the log's lock since %d: %w", p.client, p.m.k, l.granted, err))
			return
		}
		w.logReads, w.logHoles = w.logReads+1, w.log.holes+w.hand.holes
	case kind == sim.FileAppend && op.Output[0] == 0 && op.Output[1] != swarmRec:
		w.fail(fmt.Errorf("client %d on mount %d: %s wrote %d bytes", p.client, p.m.k, swarmCall(op), op.Output[1]))
	case l.letGo:
		if op.Output[0] == 0 && l.id != 0 && !l.lost && !p.m.lost[p.fh] && !p.m.left(l.granted) {
			if err := lg.kept(l.id); err != nil {
				w.fail(fmt.Errorf("client %d on mount %d let go of the log's lock, held since %d: %w", p.client, p.m.k, l.granted, err))
				return
			}
			w.appends++
		}
		*l = logProc{}
	}
}

// swarmLog is what the log file must hold: done, the records a reader under the lock found, in order,
// then pend, those appended since. A reader finds each of pend that is certain, its let-go having
// succeeded, and any of the rest. What it misses stays missing, and what it finds stays, but for a
// record not certain that its own mount appended, whose daemon may hold it uncommitted yet. A record
// that its writer was told is lost, or whose writer died, may leave a hole, id 0, before a later one: the daemon that
// died with it had placed that one behind it.
type swarmLog struct {
	swarmLock
	done  []uint64
	pend  []logRec
	ids   uint64
	holes int
}

// logRec is a record of the log, certain once its writer let go of it.
type logRec struct {
	id      uint64
	certain bool
	lockedChange
}

// lockedChange is a change process by made through its handle fh in a hold granted at granted. The first word its writer had of it
// stands: failed is set by a call of the handle that failed, but for a read, and synced by an fsync or a close that succeeded.
type lockedChange struct {
	by             *swarmProc
	fh             uint64
	granted        core.Tick
	failed, synced bool
}

// heard takes the answer to a call of p on its file, after the change. A kernel mounted anew gives handles of the same numbers.
func (r *lockedChange) heard(p *swarmProc, kind uint64, ok bool) {
	switch {
	case r.by != p || r.fh != p.fh || r.failed || r.synced:
	case !ok:
		r.failed = kind != sim.FileRead
	case kind == sim.FileFsync || kind == sim.FileClose:
		r.synced = true
	}
}

// lost reports whether the change may be lost for good: its writer was told so, or, with no word yet, its daemon died with
// writes of its handle or its mount left the session. One whose fsync or close succeeded is not.
func (r *lockedChange) lost() bool {
	return r.failed || !r.synced && (r.by.m.lost[r.fh] || r.by.m.left(r.granted))
}

func (r logRec) String() string {
	return fmt.Sprintf("{%#x of mount %d, certain %t, lost %t}", r.id, r.by.m.k, r.certain, r.lost())
}

// change is one the process makes now, holding its file's lock.
func (p *swarmProc) change() lockedChange {
	return lockedChange{by: p, fh: p.fh, granted: p.log.granted}
}

func (lg *swarmLog) append(p *swarmProc) uint64 {
	lg.ids++
	id := lg.ids<<16 | uint64(p.client)
	lg.pend = append(lg.pend, logRec{id: id, lockedChange: p.change()})
	return id
}

// heard takes the answer to a call of p, after the records it appended.
func (lg *swarmLog) heard(p *swarmProc, kind uint64, ok bool) {
	for i := range lg.pend {
		lg.pend[i].heard(p, kind, ok)
	}
}

// kept takes the let-go of record id: every later reader finds it.
func (lg *swarmLog) kept(id uint64) error {
	if i := slices.IndexFunc(lg.pend, func(r logRec) bool { return r.id == id }); i >= 0 {
		lg.pend[i].certain = true
		return nil
	}
	if slices.Contains(lg.done, id) {
		return nil
	}
	return fmt.Errorf("record %#x, which it let go of, was missing when the next holder read the log", id)
}

// read checks data, read from record from under the lock by a process of mount that appended own in its
// hold.
func (lg *swarmLog) read(from int, data []byte, own uint64, mount int) error {
	var ids []uint64
	for i := 0; i+swarmRec <= len(data); i += swarmRec {
		id := binary.LittleEndian.Uint64(data[i:])
		if !slices.Equal(data[i:i+swarmRec], recordBytes(id)) && !slices.Equal(data[i:i+swarmRec], make([]byte, swarmRec)) {
			return fmt.Errorf("record %d reads % x", from+i/swarmRec, data[i:i+swarmRec])
		}
		ids = append(ids, id)
	}
	if len(data)%swarmRec != 0 {
		return fmt.Errorf("the log ends %d bytes into record %d", len(data)%swarmRec, from+len(ids))
	}
	old := lg.done[from:]
	if len(ids) < len(old) || !slices.Equal(ids[:len(old)], old) {
		return fmt.Errorf("records from %d read %#x, want %#x first", from, ids, old)
	}
	found := ids[len(old):]
	i, settled := 0, 0
	var open, holes []logRec
	for _, r := range lg.pend {
		switch {
		case i < len(found) && found[i] == r.id:
			if i++; len(open) == 0 && (r.certain || r.by.m.k != mount) {
				settled = i
			} else {
				open = append(append(open, holes...), r)
			}
			holes = nil
		case r.certain || r.id == own:
			return fmt.Errorf("record %#x is missing: records from %d read %#x, want %#x and then of %v", r.id, from, ids, old, lg.pend)
		case i < len(found) && found[i] == 0 && r.lost():
			i, holes = i+1, append(holes, r)
		}
	}
	if i < len(found) {
		return fmt.Errorf("record %#x is out of place: records from %d read %#x, want %#x and then of %v", found[i], from, ids, old, lg.pend)
	}
	if len(holes) > 0 {
		return fmt.Errorf("the log ends in zeros: records from %d read %#x, want %#x and then of %v", from, ids, old, lg.pend)
	}
	for _, id := range found[:settled] {
		if id == 0 {
			lg.holes++
		}
	}
	lg.done, lg.pend = append(lg.done, found[:settled]...), open
	return nil
}

func recordBytes(id uint64) []byte {
	b := make([]byte, 0, swarmRec)
	for i := range uint64(swarmRec / 8) {
		b = binary.LittleEndian.AppendUint64(b, id+i<<56)
	}
	return b
}
