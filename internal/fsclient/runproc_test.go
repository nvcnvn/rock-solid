package fsclient

import (
	"encoding/binary"
	"fmt"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// runProc is a process of the mount: it opens a file, reads it, reads it through a mapping, or as
// the file's one writer writes it whole and fsyncs, then closes it, idle up to 2 ms between calls.
type runProc struct {
	d             *daemon
	p             *sim.Process
	open, closing bool
	// silent is set while a close with no FLUSH runs, which reports no loss.
	silent        bool
	file          int
	id            uint64
	written, size int64
	// writing is set while its last call is a write, whose bytes that did not land go again.
	writing bool
	left    int
	// edge is the end of a chunk its last write reached, which its next goes on from, 0 for none.
	edge int64
	wake core.Tick
	// client is its number in the history, op the index of its last call, and failed set once a
	// call failed, after which it stops. name and ino are the name it opened and the inode of the
	// file it holds, and openAt when it sent that open.
	client uint32
	op     int
	failed bool
	name   string
	ino    uint64
	openAt core.Tick
	// openedAt is when its open returned.
	openedAt core.Tick
	// closed is the handle its last close closes; direct is set when its open's answer was direct I/O.
	closed uint64
	direct bool
	// reported is when its last fsync or close that failed EIO or ENOSPC returned, and owed, if not
	// 0, when a device refused a flush of its file while it held it, a loss its next fsync or close
	// invoked since reports.
	reported, owed core.Tick
	// reportedBy is the last call counted as such a report, a write that syncs too, by its number in the history, plus one.
	reportedBy int
	// reader is set while its handle is one opened read-only, and told is when its daemon marked the
	// handle with a loss, 0 for none, both as of the last pass the process held it.
	reader bool
	told   core.Tick
	// linger is the most a lingering handle waits before each call.
	linger core.Tick
	// truncCalled and truncAt are when its last truncate of the file it holds was called and returned.
	truncCalled, truncAt core.Tick
	// lost is set from an adoption that listed its handle Lost, whose EIO the next fsync or close,
	// the call at lostFrom or after, takes: lostBy, plus one. crashMtime is the file's stored mtime
	// at its daemon's last crash, 0 if unknown, and lostMtime that at the crash that lost its
	// writes, which a commit of theirs, by that call at the latest, raises: one in flight at the
	// crash may land after it.
	lost                  bool
	lostFrom, lostBy      int
	crashMtime, lostMtime int64
	// lostAt is when an adoption, or the open after one, listed its handle Lost, and shortAt when a write of its whose
	// error the kernel dropped last returned (dropsError).
	lostAt, shortAt core.Tick

	// copied is its last copy that returned since its open, which a read back checks, and copying
	// and backing are set while its last call is a copy or that read. untrusted is set once a call
	// of its handle failed, as its writes may be lost: it copies no more.
	copied                      copyRange
	copying, backing, untrusted bool
	// reach is how far the file may have reached before its last write, or its copies before its last
	// copy, and took how far the chunk writes of that write or copy the devices took go.
	reach, took int64
}

func (pr *runProc) Ready() bool {
	return pr.d.ready && !pr.failed && !pr.p.Busy() && pr.d.n.Context().Now >= pr.wake
}

func (pr *runProc) Wake() (core.Tick, bool) { return pr.wake, pr.d.ready && !pr.failed && !pr.p.Busy() }

func (pr *runProc) Next(ctx *core.Context, acts []core.Action) []core.Action {
	return pr.d.pass(ctx, acts, func() {
		before := len(pr.d.r.hist.Ops())
		pr.next()
		if len(pr.d.r.hist.Ops()) > before {
			pr.op = before
		}
		pr.wake = ctx.Now + core.Tick(pr.d.r.rng.Below(2000))
		if pr.linger != 0 && pr.open {
			pr.wake += core.Tick(pr.d.r.rng.Below(uint64(pr.linger)))
		}
		if pr.edge != 0 && len(pr.d.r.hist.Ops()) > before {
			pr.wake = ctx.Now
		}
	})
}

func (pr *runProc) next() {
	r, p := pr.d.r, pr.p
	if pr.writing {
		op := r.hist.Ops()[pr.op]
		pr.written, pr.writing = int64(op.Input[1]), false
		if p.Errno == 0 {
			pr.written += int64(op.Output[1])
			if op.Output[1] < op.Input[2] && r.refusedThrough(pr.d.k, op) {
				pr.takeBack(op)
			}
		}
	}
	if pr.open && pr.ino == 0 && p.Errno == 0 {
		op := r.hist.Ops()[pr.op]
		pr.ino, pr.direct = op.Output[1], op.Output[2]&fuseproto.OpenDirectIO != 0
		pr.openedAt = op.Complete
		r.opened(pr)
		if pr.id != 0 {
			pr.size = max(pr.size, r.sizes[pr.ino])
		}
	}
	if r.copying {
		r.copyNext(pr)
	}
	if pr.silent {
		pr.lost, pr.owed, pr.told = false, 0, 0
	}
	pr.noteShort()
	lostEIO := pr.lost && r.lostCall(pr)
	// A process holding no file idles on the call it last took, which next takes again: that
	// call was checked, and its handle's inode is gone.
	if p.Errno != 0 && pr.open {
		op := r.hist.Ops()[pr.op]
		if !lostEIO && !r.excused(pr, op, p.Errno) {
			if r.errnoErr == nil {
				r.errnoErr = fmt.Errorf("client %d's system call %+v failed with errno %d", pr.client, op, p.Errno)
				if r.mix != nil {
					r.errnoErr = r.sliced(r.mixFacts(pr.ino, pr.openAt, pr.client), r.errnoErr)
				}
			}
			pr.failed = true
			return
		}
		pr.failedUnder(op)
		if p.Errno == int32(ENOSPC) && r.refusedThrough(pr.d.k, op) {
			pr.takeBack(op)
			pr.goOn(op)
		} else {
			pr.untrusted = true
		}
		if lostEIO {
			pr.size, pr.left = pr.written, 0
		}
	}
	pr.noteRead()
	if r.writeBack && !pr.silent {
		r.lossReported(pr)
	}
	r.lateReported(pr)
	r.lateRead(pr)
	pr.silent = false
	if pr.closing {
		if f := &r.files[pr.file]; f.writer == pr {
			f.writer = nil
		}
		pr.open, pr.closing, pr.id, pr.ino, pr.reported, pr.owed = false, false, 0, 0, 0, 0
		pr.copied, pr.untrusted = copyRange{}, false
	}
	if r.mix != nil {
		pr.mixNext()
		return
	}
	if r.truncating {
		pr.truncNext()
		return
	}
	rng := r.rng
	switch {
	case !pr.open:
		pr.file, pr.open, pr.left = int(rng.Below(2)), true, int(rng.Range(1, 4))
		f := &r.files[pr.file]
		if f.ino == 0 {
			pr.open = false
			return
		}
		flags := uint32(0)
		if f.writer == nil && rng.Chance(1, 2) {
			r.ids++
			f.writer, pr.id, pr.written, flags = pr, r.ids, 0, 2
			pr.size = 8 * int64(rng.Range(1, 1536))
		}
		pr.name, pr.openAt, pr.linger = f.name, r.s.Time(), 0
		if r.lapsing && flags == 0 && r.s.Time() < pr.d.cutUntil {
			pr.linger = runLease
		}
		p.Open(f.name, flags)
	case pr.id != 0 && pr.written < pr.size && (pr.left == 0 || rng.Chance(3, 4)):
		n := min(pr.size-pr.written, 8*int64(rng.Range(1, 1024)))
		// A quarter of the writes are an io_uring's through O_DIRECT|O_DSYNC, cut in up to 4 WRITEs.
		if data := words(pr.id, pr.written, int(n)); (pr.id+uint64(pr.written/8))%4 == 3 && !r.zeroOwed {
			p.WriteSynced(pr.written, data, max(8, int(n)/32*8))
		} else {
			p.Write(pr.written, data)
		}
		pr.written, pr.writing, pr.reach, pr.took = pr.written+n, true, r.sizes[pr.ino], 0
		r.sizes[pr.ino] = max(r.sizes[pr.ino], pr.written)
	case r.copying && pr.id != 0 && !pr.untrusted && pr.left > 0 && pr.written >= 8 && rng.Chance(1, 3):
		pr.copyCall()
	case pr.left > 0:
		pr.left--
		off, n := 8*int64(rng.Below(uint64(r.sizes[pr.ino]+sim.PageSize)/8)), 8*int(rng.Range(1, 1024))
		switch k := rng.Below(5); {
		case k == 0 && pr.id != 0:
			syncEither(p, off)
		case k < 2:
			p.MapRead(off, n)
		default:
			p.Read(off, n)
		}
	default:
		pr.closed = p.Fh()
		pr.close()
	}
}

// dropsError reports whether op, a call of pr's, may have hidden an error: a write that syncs through a direct handle and
// returned fewer bytes than it was given. The kernel sends its WRITEs one by one and drops the error of one that follows
// others (fuse_direct_io). A loss that error reports counts as told to a close, so the next sync tells of it again
// (lostToWrite), and a close need not.
func (pr *runProc) dropsError(op sim.Op) bool {
	return pr.direct && sim.Syncs(op) && op.Output[0] == 0 && op.Output[1] < op.Input[2]
}

// noteShort notes pr's last call in shortAt if it may have hidden an error.
func (pr *runProc) noteShort() {
	if ops := pr.d.r.hist.Ops(); pr.op < len(ops) && ops[pr.op].Client == pr.client && pr.dropsError(ops[pr.op]) {
		pr.shortAt = ops[pr.op].Complete
	}
}

// fh is the handle pr holds: its open file's, or, while its close waits for the FLUSH, the one it
// closes, which a successor's answer to the resent FLUSH reports a loss to.
func (pr *runProc) fh() uint64 {
	if pr.closing && pr.p.Busy() {
		return pr.closed
	}
	return pr.p.Fh()
}

// noteRead notes pr's last call, once it returned, in freedReads or droppedReads if it is a read
// that the free of its file may have cut short or during which the kernel discarded an attribute
// answer that showed a change. The process notes it as it takes its next call, and the checks that
// read them note the last call of each process, which the run may end before.
func (pr *runProc) noteRead() {
	r, p := pr.d.r, pr.p
	if p.Errno != 0 || !pr.open || p.Busy() {
		return
	}
	op := r.hist.Ops()[pr.op]
	if (op.Input[0]&0xff == sim.FileRead || op.Input[0]&0xff == sim.FileMapRead) && r.freedUnder(pr, op) {
		r.freedReads[pr.op] = true
	}
	if op.Input[0]&0xff == sim.FileRead && attrsDropped(pr, op.Invoke) {
		r.droppedReads[pr.op] = true
	}
}

// failedUnder takes back an open that failed under a fault: the process holds no file. A process
// whose handle fails as its daemon took a new session since its open closes it next. A write
// refused ENOSPC goes again, as its writer still covers the whole file.
func (pr *runProc) failedUnder(op sim.Op) {
	r := pr.d.r
	if op.Input[0]&0xff == sim.FileOpen {
		if f := &r.files[pr.file]; f.writer == pr {
			f.writer = nil
		}
		pr.open, pr.id, pr.ino = false, 0, 0
	}
	if pr.open && r.fenced(pr, op) {
		pr.size, pr.left = pr.written, 0
	}
	if op.Input[0]&0xff == sim.FileWrite && pr.p.Errno == int32(ENOSPC) {
		pr.written = int64(op.Input[1])
	}
}

// words is n bytes at off as a handle id writes them for CloseToOpen.
func words(id uint64, off int64, n int) []byte {
	b := make([]byte, n)
	for i := 0; i+8 <= n; i += 8 {
		binary.LittleEndian.PutUint64(b[i:], id<<32|uint64(off+int64(i))/8)
	}
	return b
}

// runPool is the pool the daemon's mount allocates from. While the run injects faults it refuses
// one allocation in allocOdds, and it frees a buffer only after copying it into each send of it still
// in the network.
type runPool struct {
	core.BufPool
	d *daemon
}

// allocOdds is the odds against an allocation being refused.
const allocOdds = 100

func (p runPool) Alloc(n int) (core.IOBuf, error) {
	if r := p.d.r; p.d.injects() && r.rng.Chance(1, allocOdds) {
		r.faultAt[p.d.k] = append(r.faultAt[p.d.k], r.s.Time())
		r.tape.Record(0, 0, p.d.k, "daemon %d's pool refuses %d bytes", p.d.k, n)
		return core.NoBuf, &core.PoolExhaustedError{Requested: n}
	}
	return p.BufPool.Alloc(n)
}

func (p runPool) Free(b core.IOBuf) {
	p.d.r.s.Detach(p.d.n.ID(), b)
	p.BufPool.Free(b)
}

// close closes the process's file, half the time with no FLUSH in a silent run.
func (pr *runProc) close() {
	pr.closing = true
	if pr.silent = pr.d.r.silent && pr.d.r.rng.Chance(1, 2); pr.silent {
		pr.p.CloseSilent()
		return
	}
	pr.p.Close()
}

// endCloses ends the closes with no FLUSH that a pass of the daemon ended.
func (d *daemon) endCloses() {
	for _, pr := range d.procs {
		pr.noteHandle()
		pr.endClose()
	}
}

// noteHandle takes reader and told from the process's handle at its daemon.
func (pr *runProc) noteHandle() {
	m := pr.d.g.m
	if m == nil || m.handles[pr.p.Fh()] == nil {
		return
	}
	switch h := m.handles[pr.p.Fh()]; {
	case h.lost == 0:
		pr.reader, pr.told = h.readOnly, 0
	case pr.told == 0:
		pr.reader, pr.told = h.readOnly, pr.d.r.s.Time()
	}
}

// endClose ends a close with no FLUSH once the daemon let go of its handle, which it does after the
// commit of what the file owed.
func (pr *runProc) endClose() {
	r, d, fh := pr.d.r, pr.d, pr.p.Released()
	if fh == 0 || d.g.m == nil || d.g.m.handles[fh] != nil {
		return
	}
	now := r.s.Time()
	pr.p.EndClose(!r.faulted(d.k, pr.openAt, now) && !within(r.takes[d.k], pr.openAt, now) && !within(r.refusedAt[d.k][pr.ino], pr.openAt, now))
}

// syncEither syncs p's file, by fdatasync for every other multiple of 8 v is, so that a run takes
// both and draws nothing more.
func syncEither(p *sim.Process, v int64) {
	if v/8%2 == 0 {
		p.Fdatasync()
	} else {
		p.Fsync()
	}
}
