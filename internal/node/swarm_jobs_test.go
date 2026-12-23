package node

import (
	"encoding/binary"
	"fmt"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// The jobs a swarm run's process may have.
const (
	jobLog = iota
	jobNames
	jobFile
	jobSync
	swarmJobs
)

var jobNamesOf = [swarmJobs]string{"log", "names", "file", "commit"}

const (
	swarmLogName   = "log"
	swarmRec       = 64
	swarmShared    = 2
	flagsRead      = 0
	flagsCreate    = 0o302
	flagsAppend    = 0o2002
	swarmLogBehind = 4
	// swarmHoldPace is what of its pace a process waits at most between its calls while it holds the log's
	// lock: the fastest does its work within the commit of a neighbour's close.
	swarmHoldPace = 40
)

// swarmPaces are the longest waits between two calls a process may draw: where every process of a node
// always waits for a lock, the node never lets go of it.
var swarmPaces = [...]core.Tick{8_000, 40_000, 300_000}

// swarmProc is a process of a swarm run, doing one job for its life: next makes its next call, step
// says where in the job it is.
type swarmProc struct {
	w         *swarmRun
	m         *swarmMount
	p         *sim.Process
	client    uint32
	slot, job int
	rng       *core.Rand
	wake      core.Tick
	pace      core.Tick
	// op is its last call in the history, -1 before the first and once taken; openAt when it opened its
	// file, fh its handle.
	op     int
	step   int
	openAt core.Tick
	fh     uint64
	log    logProc
	file   fileProc
	sync   syncProc
	// failed is set once a call on its open file failed, after which it closes the file, and closed once
	// it has nothing more to do in a run that drains.
	failed, closed bool
}

func (p *swarmProc) Ready() bool {
	return p.w.jobsRun(p) && !p.p.Busy() && p.w.err == nil && p.w.s.Time() >= p.wake
}

func (p *swarmProc) Next(_ *core.Context, acts []core.Action) []core.Action {
	h := p.w.hist
	if p.op >= 0 {
		op := h.Ops()[p.op]
		p.op = -1
		if !p.took(op) {
			return acts
		}
	}
	before := len(h.Ops())
	[swarmJobs]func(){p.logNext, p.nameNext, p.fileNext, p.syncNext}[p.job]()
	if len(h.Ops()) > before {
		p.op = before
	}
	idle := p.pace
	if p.job == jobLog && p.step != logLock {
		idle /= swarmHoldPace
	}
	p.wake = p.w.s.Time() + core.Tick(p.rng.Below(uint64(idle)))
	p.m.drain()
	return acts
}

// took takes the result of the process's last call, and reports whether the run goes on: a call that
// failed with no excuse ends it.
func (p *swarmProc) took(op sim.Op) bool {
	e, kind := int32(op.Output[0]), op.Input[0]&0xff
	p.w.calls++
	opens := kind == sim.FileOpen || kind == sim.FileCreate
	if opens && e == 0 {
		p.openAt, p.fh = op.Invoke, p.p.Fh()
		delete(p.m.lost, p.fh)
	}
	names := opens || kind == sim.FileUnlink || kind == sim.FileRename
	switch {
	case e == 0:
	case names && p.job == jobNames && (e == int32(fsclient.ENOENT) || e == int32(fsclient.EEXIST) || e == int32(fsclient.ESTALE)):
	case e == int32(fsclient.EIO):
		from := op.Invoke
		if !names {
			from = p.openAt
		}
		if !p.m.left(from) && (names || p.m.lostAt[op.Input[0]>>8] < from) {
			p.w.fail(fmt.Errorf("client %d on mount %d: %s fails EIO, its mount in one session and no write of the file lost since %d", p.client, p.m.k, swarmCall(op), from))
			return false
		}
		p.w.excused++
	case e == int32(fsclient.ENOSPC) && !names && p.m.noSpaceAt >= p.openAt:
		p.w.noSpace++
	default:
		p.w.fail(fmt.Errorf("client %d on mount %d: %s fails with errno %d", p.client, p.m.k, swarmCall(op), e))
		return false
	}
	switch p.job {
	case jobLog:
		p.logTook(op)
	case jobFile:
		p.fileTook(op)
	case jobSync:
		p.syncTook(op)
	}
	return p.w.err == nil
}

// nameNext makes the names job's next call: it creates its own name or a shared one, renames its own
// over a shared one, unlinks and opens either, closing what it opened first.
func (p *swarmProc) nameNext() {
	if p.p.Fh() != 0 {
		p.p.Close()
		return
	}
	if p.w.draining {
		p.closed = true
		return
	}
	own, shared := fmt.Sprintf("t%d", p.slot), fmt.Sprintf("s%d", p.rng.Below(swarmShared))
	name := own
	if p.rng.Chance(1, 2) {
		name = shared
	}
	switch p.rng.Below(5) {
	case 0, 1:
		p.p.Create(name, flagsCreate)
	case 2:
		p.p.Rename(own, shared)
	case 3:
		p.p.Unlink(name)
	case 4:
		p.p.Open(name, flagsRead)
	}
}

// logProc is a process's place in the log job. It takes the log's lock, reads the log's tail before
// its append, after it or both, and lets go by an unlock or by its close.
type logProc struct {
	// granted is when it was granted the lock it holds, id the record it appends in the hold, lost set once a
	// call of the hold failed, and letGo while its let-go is under way.
	granted core.Tick
	id      uint64
	lost    bool
	letGo   bool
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

func (p *swarmProc) logNext() {
	w, l := p.w, &p.log
	if p.p.Fh() == 0 {
		if w.draining {
			p.closed = true
			return
		}
		p.step, p.failed = logLock, false
		p.p.Open(swarmLogName, flagsAppend)
		return
	}
	if l.granted == 0 && p.step != logLock {
		p.step = logLock
	}
	switch p.step {
	case logLock:
		if w.draining || p.failed || p.rng.Chance(1, 8) {
			p.p.Close()
			return
		}
		p.step = logFirst
		p.p.Lock(true)
	case logFirst:
		p.step = logAppend
		if p.rng.Chance(1, 2) {
			p.readLog()
			return
		}
		fallthrough
	case logAppend:
		p.step = logLast
		if p.trusted() {
			l.id = w.log.append(p)
			p.p.Append(recordBytes(l.id))
			return
		}
		fallthrough
	case logLast:
		p.step = logLetGo
		if p.rng.Chance(1, 2) {
			p.readLog()
			return
		}
		fallthrough
	case logLetGo:
		l.letGo = true
		if w.log.holder == p {
			w.log.holder = nil
		}
		if p.rng.Chance(1, 2) {
			p.p.Lock(false)
		} else {
			p.p.Close()
		}
	}
}

// trusted reports whether the process relies on its lock: no call of the hold failed, its mount held
// one session since the grant, and no daemon died with a write of its handle.
func (p *swarmProc) trusted() bool {
	return !p.log.lost && !p.m.lost[p.fh] && p.m.relies(p.log.granted)
}

func (p *swarmProc) readLog() {
	lg := &p.w.log
	p.log.from = max(len(lg.done)-swarmLogBehind, 0)
	p.p.Read(int64(p.log.from*swarmRec), (len(lg.done)-p.log.from+len(lg.pend)+4)*swarmRec)
}

func (p *swarmProc) logTook(op sim.Op) {
	w, l := p.w, &p.log
	lg := &w.log
	kind := op.Input[0] & 0xff
	if op.Output[0] != 0 {
		l.lost, p.failed = true, true
	}
	switch {
	case kind == sim.FileLock && op.Input[1] == 1:
		if op.Output[0] != 0 {
			p.step = logLock
			return
		}
		*l = logProc{granted: op.Complete}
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
		w.logReads++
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
// record not certain that its own mount appended, whose daemon may hold it uncommitted yet.
type swarmLog struct {
	done         []uint64
	pend         []logRec
	ids          uint64
	holder, last *swarmProc
}

type logRec struct {
	id      uint64
	mount   int
	certain bool
}

func (lg *swarmLog) append(p *swarmProc) uint64 {
	lg.ids++
	id := lg.ids<<16 | uint64(p.client)
	lg.pend = append(lg.pend, logRec{id: id, mount: p.m.k})
	return id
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
		if !slices.Equal(data[i:i+swarmRec], recordBytes(id)) {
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
	var open []logRec
	for _, r := range lg.pend {
		if i < len(found) && found[i] == r.id {
			if i++; len(open) == 0 && (r.certain || r.mount != mount) {
				settled = i
			} else {
				open = append(open, r)
			}
		} else if r.certain || r.id == own {
			return fmt.Errorf("record %#x is missing: records from %d read %#x, want %#x and then of %+v", r.id, from, ids, old, lg.pend)
		}
	}
	if i < len(found) {
		return fmt.Errorf("record %#x is out of place: records from %d read %#x, want %#x and then of %+v", found[i], from, ids, old, lg.pend)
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

var swarmCallNames = map[uint64]string{sim.FileOpen: "open", sim.FileRead: "read", sim.FileClose: "close", sim.FileLock: "lock", sim.FileAppend: "append", sim.FileWrite: "write", sim.FileFsync: "fsync",
	sim.FileCreate: "create", sim.FileUnlink: "unlink", sim.FileRename: "rename"}

func swarmCall(op sim.Op) string {
	kind := op.Input[0] & 0xff
	s := swarmCallNames[kind]
	switch kind {
	case sim.FileOpen, sim.FileCreate, sim.FileUnlink:
		s += " " + sim.UnpackName(op.Input[2])
	case sim.FileRename:
		s += " " + sim.UnpackName(op.Input[2]) + " to " + sim.UnpackName(op.Input[3])
	default:
		s += fmt.Sprintf(" of inode %d %v", op.Input[0]>>8, op.Input[1:])
	}
	if !op.Done {
		return fmt.Sprintf("%s from %d, not returned", s, op.Invoke)
	}
	return fmt.Sprintf("%s from %d to %d, answered %v", s, op.Invoke, op.Complete, op.Output)
}
