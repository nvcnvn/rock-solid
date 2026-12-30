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
	if l.granted != 0 && !l.letGo && p.trusted() && !slices.ContainsFunc(p.m.g.Locks(nil), func(k fsclient.Lock) bool { return k.Owner == uint64(p.client)+1 }) {
		w.fail(fmt.Errorf("client %d holds the log's lock since %d, and the daemon of mount %d, adopted %d times, knows no lock of it", p.client, l.granted, p.m.k, p.m.adoptions))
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
	lg.heard(p.m, p.fh, kind, op.Output[0] == 0)
	switch {
	case kind == sim.FileLock && op.Input[1] == 1:
		if op.Output[0] != 0 {
			p.step = logLock
			return
		}
		*l, p.quick = logProc{granted: op.Complete, quick: p.quick}, false
		if !p.trusted() {
			l.lost = true
			return
		}
		w.locks++
		if h := lg.holder; h != nil && h != p && h.trusted() {
			w.fail(fmt.Errorf("client %d on mount %d is granted the log's lock at %d, which client %d on mount %d holds since %d", p.client, p.m.k, op.Complete, h.client, h.m.k, h.log.granted))
			return
		}
		if lg.last != nil && lg.last.m != p.m {
			w.handed++
			if p.job == jobHand {
				w.handOns++
			}
		}
		lg.holder, lg.last = p, p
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
	done         []uint64
	pend         []logRec
	ids          uint64
	holder, last *swarmProc
	holes        int
}

// logRec is a record appended through handle fh of mount m in a hold granted at granted. The first word its writer had of it
// stands: failed is set by a call of the handle that failed, but for a read, and synced by an fsync or a close that succeeded.
type logRec struct {
	id                      uint64
	m                       *swarmMount
	fh                      uint64
	granted                 core.Tick
	certain, failed, synced bool
}

// lost reports whether the record may be lost for good: its writer was told so, or, with no word yet, its daemon died with
// writes of its handle or its mount left the session. One whose fsync or close succeeded is not.
func (r *logRec) lost() bool {
	return r.failed || !r.synced && (r.m.lost[r.fh] || r.m.left(r.granted))
}

func (r logRec) String() string {
	return fmt.Sprintf("{%#x of mount %d, certain %t, lost %t}", r.id, r.m.k, r.certain, r.lost())
}

func (lg *swarmLog) append(p *swarmProc) uint64 {
	lg.ids++
	id := lg.ids<<16 | uint64(p.client)
	lg.pend = append(lg.pend, logRec{id: id, m: p.m, fh: p.fh, granted: p.log.granted})
	return id
}

// heard takes the answer to a call through handle fh of mount m, after the records appended through it.
func (lg *swarmLog) heard(m *swarmMount, fh, kind uint64, ok bool) {
	for i := range lg.pend {
		r := &lg.pend[i]
		switch {
		case r.m != m || r.fh != fh || r.failed || r.synced:
		case !ok:
			r.failed = kind != sim.FileRead
		case kind == sim.FileFsync || kind == sim.FileClose:
			r.synced = true
		}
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
			if i++; len(open) == 0 && (r.certain || r.m.k != mount) {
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
