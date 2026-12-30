package node

import (
	"fmt"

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
	jobHand
	jobCut
	swarmJobs
)

var jobNamesOf = [swarmJobs]string{"log", "names", "file", "commit", "hand-on", "cut"}

const (
	flagsRead   = 0
	flagsWrite  = 2
	flagsCreate = 0o302
	flagsAppend = 0o2002
	// swarmHoldPace is what of its pace a process waits at most between its calls while it holds the log's
	// lock: the fastest does its work within the commit of a neighbour's close.
	swarmHoldPace = 40
)

// swarmPaces are the longest waits between two calls a process may draw: where every process of a node
// always waits for a lock, the node never lets go of it.
var swarmPaces = [...]core.Tick{8_000, 40_000, 300_000}

// handWithin is how soon a neighbour asks for the hand-on job's lock once a process lets go of it.
const handWithin core.Tick = 500

// swarmProc is a process of a swarm run, doing one job for its life: next makes its next call, step
// says where in the job it is.
type swarmProc struct {
	w      *swarmRun
	m      *swarmMount
	p      *sim.Process
	client uint32
	// unfound is one more than the last call during which unfoundDown held.
	unfound   int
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
	// quick has the process's next hold be a neighbour's of a release: it appends and unlocks at once, and wakes nobody.
	quick bool
	// failed is set once a call on its open file failed, after which it closes the file, and closed once
	// it has nothing more to do in a run that drains.
	failed, closed bool
	// reports is set once a read failed for a loss of its file no fsync reported: an fsync is its next call.
	reports bool
	// heldAt is when the run, as it ends, last saw the PG of its file stopped for a disk held down.
	heldAt core.Tick
}

// fileName is the file the process is at, empty for the names job, whose files hold no chunk.
func (p *swarmProc) fileName() string {
	switch p.job {
	case jobLog:
		return swarmLogName
	case jobHand:
		return swarmHandName
	case jobCut:
		return swarmCutName
	case jobFile:
		return fmt.Sprintf("%s%d", swarmFileName, p.file.file)
	case jobSync:
		return fmt.Sprintf("%s%d", swarmSyncName, p.sync.slot)
	}
	return ""
}

func (p *swarmProc) Ready() bool {
	return p.w.jobsRun(p) && !p.p.Busy() && p.w.err == nil && p.w.s.Time() >= p.wake
}

func (p *swarmProc) Next(_ *core.Context, acts []core.Action) []core.Action {
	h := p.w.hist
	if p.op >= 0 {
		i := p.op
		p.op = -1
		if !p.took(i) {
			return acts
		}
	}
	before := len(h.Ops())
	if p.reports && p.p.Fh() != 0 {
		p.p.Fsync()
	} else {
		[swarmJobs]func(){p.logNext, p.nameNext, p.fileNext, p.syncNext, p.logNext, p.cutNext}[p.job]()
	}
	p.reports = false
	if len(h.Ops()) > before {
		p.op = before
	}
	idle := p.pace
	switch {
	case p.job != jobLog && p.job != jobHand && p.job != jobCut || p.step == logLock:
	case p.job == jobHand && p.log.letGo:
	case p.job == jobHand:
		idle /= 100 * swarmHoldPace
	default:
		idle /= swarmHoldPace
	}
	p.wake = p.w.s.Time() + core.Tick(p.rng.Below(uint64(idle)))
	if p.job == jobHand && p.log.letGo && !p.log.quick {
		p.handOver()
	}
	p.m.drain()
	return acts
}

// handOver has the processes away from the hand-on job's lock ask for it as this one lets go: a neighbour within the release,
// to append and unlock at once, since the daemon grants it beside a release only to a call made meanwhile, and another node's soon after.
func (p *swarmProc) handOver() {
	for _, m := range p.w.mounts {
		for _, q := range m.procs {
			if q == p || q.job != jobHand || q.p.Busy() || q.log.granted != 0 && !q.log.letGo {
				continue
			}
			within := handWithin
			if q.quick = m == p.m; !q.quick {
				within *= 40
			}
			q.wake = p.w.s.Time() + core.Tick(q.rng.Below(uint64(within)))
		}
	}
}

// took takes the result of the process's last call, operation i, and reports whether the run goes on: a call that
// failed with no excuse ends it. A read that the kernel stopped at a failed READ returns the bytes before it and no
// error; it counts as the failure it met, which the next read would return. So does a write that stored fewer bytes than asked.
func (p *swarmProc) took(i int) bool {
	op := p.w.hist.Ops()[i]
	if e := p.w.hist.StoppedBy(i); e != 0 {
		op.Output[0] = uint64(e)
	}
	e, kind := int32(op.Output[0]), op.Input[0]&0xff
	if kind == sim.FileWrite && e == 0 && op.Output[1] < op.Input[2] {
		e, op.Output[0] = int32(fsclient.EIO), uint64(fsclient.EIO)
	}
	p.w.calls++
	opens := kind == sim.FileOpen || kind == sim.FileCreate
	if opens && e == 0 {
		p.openAt, p.fh = op.Invoke, p.p.Fh()
		delete(p.m.lost, p.fh)
	}
	names := opens || kind == sim.FileUnlink || kind == sim.FileRename || kind == sim.FileLink
	switch {
	case e == 0:
	case names && p.job == jobNames && (e == int32(fsclient.ENOENT) || e == int32(fsclient.EEXIST) || e == int32(fsclient.ESTALE)):
	case e == int32(fsclient.EIO):
		from := op.Invoke
		if !names {
			from = p.openAt
		}
		held := (kind == sim.FileRead || kind == sim.FileFsync) && p.m.lossHeld(op.Input[0]>>8, op)
		p.reports = held && kind == sim.FileRead
		if !p.m.left(from) && (names || p.m.lostAt[op.Input[0]>>8] < from) && !held && !p.m.refuses(op) && p.unfound != i+1 && !p.m.dropsAttrs(op, p.p.AttrErrno, p.p.AttrDropped) {
			p.w.fail(fmt.Errorf("client %d on mount %d: %s fails EIO, its mount in one session, no write of the file lost since %d and no process relying on a lock of a session before", p.client, p.m.k, swarmCall(op), from))
			return false
		}
		p.w.excused++
	default:
		p.w.fail(fmt.Errorf("client %d on mount %d: %s fails with errno %d", p.client, p.m.k, swarmCall(op), e))
		return false
	}
	switch p.job {
	case jobLog, jobHand:
		p.logTook(op)
	case jobCut:
		p.cutTook(op)
	case jobFile:
		p.fileTook(op)
	case jobSync:
		p.syncTook(op)
	}
	return p.w.err == nil
}
