package fsclient

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

const invAdopted = "an adopting daemon's state lists every file handle the kernel holds, each one that lost acknowledged writes fails its next fsync or close with EIO after committing its file's attributes, and once the run is quiet a daemon holds no handle the kernel does not"

// adoptRun is the run's crash with adoption, set by adopting: a daemon whose kernel answered INIT
// leaves its node's holder the mount, kept, which its successor adopts, as cmd/rock-solid's adopt
// does, rather than mounting again: the kernel and its processes live on, and the successor
// writes FUSE_NOTIFY_RESEND, then resumes the state's session under a new incarnation, which the
// run's session table raises, holding every request until each device holds that table, or, when
// the state's session is no longer live, takes a new one, its handles failing as fenced. Half the
// crashes cut a flush that writes the state, after some of its frames. lostOpens are the handles,
// by client and open, an adoption listed Lost, failedAt the history's index of each call that failed
// as lost, true with no fault to excuse it, and unclaimed those listed Lost that no process held, by node until its
// daemon's next start, handed out again to an OPEN the crash left in flight; resumed the times of
// the adoptions that resumed their session, by node, faults kept apart from faultAt, all
// every adoption, and woke the times each node resumed from a stop, and each successor took a
// state whose Sleep its node's clocks had slept past, as the sim tells. adoptions, cuts and failed count the adoptions, the crashes that cut a state's flush and the calls failed as lost.
// procsUnseen has the end check count no process's handle, a failure scripted for the dump tests.
type adoptRun struct {
	adopting, procsUnseen bool
	adopt                 struct {
		kept      [maxClients]*daemon
		lostOpens map[lostOpen]bool
		failedAt  map[int]bool
		// lossAt are, per client node and inode, the times acknowledged writes were lost on its mount.
		lossAt [maxClients]map[uint64][]core.Tick
		// unreported are, per client node and inode, the windows in which its mount held a loss no
		// fsync reported (seeUntold).
		unreported    [maxClients]map[uint64][][2]core.Tick
		unclaimed     [maxClients]map[uint64]core.Tick
		resumed, woke [maxClients][]core.Tick
		// lossy are those of resumed that lost what the predecessor had buffered.
		lossy                   [maxClients][]core.Tick
		all                     [maxClients][]adoption
		err                     error
		adoptions, cuts, failed int
	}
}

type lostOpen struct {
	client uint32
	at     core.Tick
}

// adoption is an adoption at at, whose state listed locks.
type adoption struct {
	at    core.Tick
	locks []Lock
}

// adoptState is a daemon's for its successor: st, stLocks, stFloor, stSession, stSleep, stAppends and stUnreported the state it last wrote, as its
// memfd holds it, from given, once the kernel's INIT was answered, when the daemon hands it to the
// holder; cutting from when its crash is due until a flush that writes the state, which the crash
// cuts, cutDone, after cutAfter of its state and frame writes; adoptsCut that its predecessor's pass was
// cut, after cutBefore writes; raised the session table's key whose devices refuse its predecessor's
// incarnation, 0 once settled.
type adoptState struct {
	// makers are the mount's processes that make and unlink names of their own, swappers those on a shared one.
	makers                  []*maker
	swappers                []*swapper
	st                      []Handle
	stLocks                 []Lock
	stSession, raised       uint64
	stFloor                 uint64
	stSleep                 Sleep
	stSent                  []FirstSent
	stAppends               []Append
	stUnreported            []Unreported
	given, cutting, cutDone bool
	adoptsCut               bool
	cutAfter, cutBefore     int
	keptDaemon
}

// cut has the adoption run's daemon d, whose crash is due, crash half the time in its next flush
// that writes the state, or 1 ms later if none comes.
func (r *fsRun) cut(d *daemon) bool {
	if !r.adopting || d.cutting || !r.rng.Chance(1, 2) {
		return false
	}
	if d.mem != nil && !d.older {
		d.lightFuse()
		return true
	}
	d.cutting, d.crashAt = true, r.s.Time()+1000
	return true
}

// keep leaves the mount of crashing daemon d to its successor, once held, else counts its abort.
func (r *fsRun) keep(d *daemon) {
	if !r.adopting || !d.given {
		r.abort(d)
		return
	}
	r.adopt.kept[d.k] = d
	s := r.current()
	for _, pr := range d.procs {
		pr.crashMtime = 0
		if s != nil && pr.ino != 0 {
			if a, _, _, ok := r.look(s, pr.ino); ok {
				pr.crashMtime = a.Mtime
			}
		}
	}
}

// heldSize is a file a process held when its node's mount aborted, and its committed size then.
type heldSize struct {
	at        core.Tick
	ino, size uint64
}

// abort counts the abort of daemon d's mount, with the size each file its processes hold has.
func (r *fsRun) abort(d *daemon) {
	now := r.s.Time()
	r.aborts[d.k] = append(r.aborts[d.k], now)
	r.tape.Record(0, 0, d.k, "daemon %d's mount aborts", d.k)
	s := r.current()
	for _, pr := range d.procs {
		if s == nil || pr.ino == 0 {
			continue
		}
		if a, _, _, ok := r.look(s, pr.ino); ok {
			r.held[d.k] = append(r.held[d.k], heldSize{now, pr.ino, a.Size})
		}
	}
}

// snapshot writes the mount's state, as the daemon writes its memfd.
func (d *daemon) snapshot() {
	d.st, d.stSession, d.stSleep, d.stSent = d.g.Handles(d.st[:0]), d.g.Session(), d.g.Sleep(), d.g.FirstSent(nil)
	d.stLocks, d.stFloor, d.stAppends = d.g.Locks(d.stLocks[:0]), 0, d.g.Appends(d.stAppends[:0])
	d.stUnreported = d.g.Unreported(d.stUnreported[:0])
	d.snapshotKept()
	if len(d.stLocks) > 0 {
		d.stFloor = d.g.LockFloor()
	}
}

// cutFlush flushes as the daemon does, writing the state into the memfd, but in the flush that
// writes the state once its crash is due only the first one to three of the state and the frames,
// in the order the mount writes them; the crash comes before the next step, and no action of its
// pass is made. From runFor, when no crash comes, it cuts nothing.
func (d *daemon) cutFlush() {
	if d.mem != nil && !d.older {
		d.keptFlush()
		return
	}
	limit := -1
	if d.cutting && d.r.s.Time() < runFor && d.g.m != nil && (d.g.m.changed || len(d.out.Openers) > 0) {
		limit = 1 + int(d.r.rng.Below(3))
	}
	n := 0
	happens := func() bool {
		n++
		return !d.cutDone && (limit < 0 || n <= limit)
	}
	d.g.Flush(d.ctx, &d.out, d.opener, func() {
		if happens() {
			d.snapshot()
		}
	}, func(frame []byte) {
		if happens() {
			d.reply(frame)
		}
	})
	d.g.checkKept()
	if limit >= 0 && !d.cutDone {
		d.cutDone, d.cutAfter, d.crashAt = true, min(n, limit), d.r.s.Time()
		d.r.adopt.cuts++
	}
	if _, ok := d.g.Params(); ok && !d.given && !d.cutDone {
		d.given = true
		d.snapshot()
	}
}

// adopted makes d the successor of old: its kernel, processes and, if still live, the session
// of its state, whose new incarnation the table raises; a state's session no longer live is a fault
// that fails each handle.
func (r *fsRun) adopted(d, old *daemon) {
	d.mount, d.procs, d.makers, d.swappers, d.ready = old.mount, old.procs, old.makers, old.swappers, true
	d.setups = old.setups
	d.adoptsCut, d.cutBefore = old.cutDone, old.cutAfter
	for _, pr := range d.procs {
		pr.d = d
	}
	now := r.s.Time()
	r.tape.Record(0, 0, d.k, "daemon %d adopts its predecessor's mount (session %d, its state's %d)", d.k, old.live, old.stSession)
	d.resumed = old.resumed
	r.adopt.all[d.k] = append(r.adopt.all[d.k], adoption{now, slices.Clone(old.stLocks)})
	r.inherit(d, old)
	if old.live != old.stSession {
		r.endFences(d.k)
		r.faultAt[d.k] = append(r.faultAt[d.k], now)
		r.takes[d.k] = append(r.takes[d.k], now)
		return
	}
	r.adopt.resumed[d.k] = append(r.adopt.resumed[d.k], now)
	if d.loses(old) {
		r.adopt.lossy[d.k] = append(r.adopt.lossy[d.k], now)
	}
	d.session, d.live, d.raised = old.stSession, old.stSession, r.key()
}

// resume writes FUSE_NOTIFY_RESEND, then resumes old's state at d, first in its first pass, and
// checks the processes against it (listed). Setup's handles the state lists are released among
// d's setup steps, as nothing resends setup's requests but a chmod (fileCall): a CREATE answered or in flight at the
// crash would otherwise leave its handle open, and a Lost one a loss no process is ever told.
func (r *fsRun) resume(d, old *daemon) {
	if err := d.mount.Write(fuseproto.AppendResend(nil)); err != nil {
		panic(err)
	}
	inc := uint64(d.ctx.Now)
	if d.raised != 0 {
		d.inc = inc
	}
	p, _ := old.g.Params()
	d.g.Resume(old.stSession, inc, p, old.st, old.stLocks, old.stFloor)
	d.g.ResumeSleep(old.stSleep)
	d.g.ResumeFirstSent(old.stSent)
	d.g.ResumeAppends(old.stAppends)
	d.g.ResumeUnreported(old.stUnreported)
	if c := d.n.Context(); old.stSleep.Known && (int64(c.Slept-old.stSleep.Slept) >= int64(core.ResumeThreshold) || c.Marker != old.stSleep.Marker) {
		r.adopt.woke[d.k] = append(r.adopt.woke[d.k], r.s.Time())
	}
	r.adopt.adoptions++
	st, lost := d.lostOf(old)
	r.listed(d, st, lost)
	if old.waiting && old.steps[old.step-1].Opcode == fuseproto.OpSetattr {
		rq := old.steps[old.step-1]
		rq.Unique = old.setupLast | fuseproto.UniqueResend
		d.steps = slices.Insert(d.steps, 0, rq)
		defer d.next()
	}
	for _, h := range old.st {
		if d.setups[h.Open] && !h.Unheld {
			d.steps = append(d.steps, fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: h.Ino, Fh: h.Fh})
		}
	}
}

// listed checks that the state st d resumed lists every handle the kernel holds, and marks each
// listed Lost, a close in flight's included: the successor fails its resent FLUSH with the loss.
func (r *fsRun) listed(d *daemon, st []Handle, lost []Unreported) {
	held, unclaimed := map[uint64]bool{}, map[uint64]core.Tick{}
	for _, pr := range d.procs {
		held[pr.fh()] = true
	}
	for _, h := range st {
		if h.Lost && d.raised != 0 && !slices.Contains(lost, Unreported{h.Ino, Told}) {
			r.lostAgain(d.k, h.Ino)
		}
		if h.Lost && d.raised != 0 && !held[h.Fh] {
			unclaimed[h.Fh] = r.s.Time()
		}
	}
	r.adopt.unclaimed[d.k] = unclaimed
	for _, pr := range d.procs {
		fh := pr.fh()
		if fh == 0 {
			continue
		}
		i := slices.IndexFunc(st, func(h Handle) bool { return h.Fh == fh })
		switch {
		case i < 0 && !pr.closing && r.adopt.err == nil:
			r.adopt.err = fmt.Errorf("at %d daemon %d's state lists no handle %d, which client %d holds", r.s.Time(), d.k, fh, pr.client)
		case i < 0 || !st[i].Lost || d.raised == 0:
		default:
			r.lose(pr, pr.op, !pr.p.Busy())
			if !st[i].ReadOnly { // Its close commits nothing.
				pr.lostMtime = pr.crashMtime
			}
		}
	}
}

// lose marks pr's handle Lost from its call at op, or the next one if that returned. Such a call, which its process may
// not have taken yet, is first judged by the loss of before, whose marks end here.
func (r *fsRun) lose(pr *runProc, op int, returned bool) {
	if returned && pr.lost && !pr.silent {
		r.lostCall(pr)
	}
	if r.adopt.lostOpens == nil {
		r.adopt.lostOpens = map[lostOpen]bool{}
	}
	r.adopt.lostOpens[lostOpen{pr.client, pr.openAt}] = true
	pr.lost, pr.lostFrom, pr.lostBy, pr.lostMtime, pr.lostAt = true, op, 0, 0, r.s.Time()
	if returned {
		pr.lostFrom++
	}
}

// opened marks Lost the handle pr's open just returned, if an adoption listed it Lost while no
// process held it.
func (r *fsRun) opened(pr *runProc) {
	fh := pr.p.Fh()
	if at, ok := r.adopt.unclaimed[pr.d.k][fh]; ok {
		delete(r.adopt.unclaimed[pr.d.k], fh)
		r.lose(pr, pr.op, true)
		pr.lostAt = at // A flush refused before the open returned is the later loss.
	}
}

// lostCall checks the call pr made last, if the first fsync, close or write that syncs since the adoption that
// listed its handle Lost, failed with EIO, after a commit of its file's attributes, unless a fault
// excuses it, and reports whether it did. In a run writing back, ENOSPC from a flush refused since
// the adoption stands for the EIO: a handle keeps only its latest loss to report. A write that syncs may
// return the error of a WRITE of its call answered before the adoption, which reports any flush refused
// since the handle's open or last report (excused), or of one a full disk refused, while another WRITE of the call
// reports the loss; one of which no WRITE landed (toldNothing), or that failed for a reason of its own, as of a file its
// owner freed, leaves the loss to the next. So does one through a direct handle that was in flight at the loss and returned fewer bytes than it was given
// (dropsError): the next call to sync must fail, and a close may return 0.
func (r *fsRun) lostCall(pr *runProc) bool {
	if pr.lostBy != 0 {
		return pr.lostBy == pr.op+1
	}
	op := r.hist.Ops()[pr.op]
	switch op.Input[0] & 0xff {
	case sim.FileFsync, sim.FileClose:
	default:
		if e := pr.p.Errno; !sim.Syncs(op) || e != 0 && e != int32(EIO) && e != int32(ENOSPC) {
			return false
		}
	}
	if pr.op < pr.lostFrom {
		_, told := r.adopt.failedAt[pr.op]
		return told
	}
	switch {
	case pr.p.Errno != 0:
	case pr.dropsError(op) && op.Invoke <= pr.lostAt:
		return false
	case op.Input[0]&0xff == sim.FileClose && pr.shortAt >= pr.lostAt:
		pr.lost = false
		return false
	}
	if pr.toldNothing(op) {
		return false
	}
	if e := pr.p.Errno; e == int32(EIO) || e == int32(ENOSPC) && (r.writeBack && (within(r.refusedAt[pr.d.k][pr.ino], pr.lostAt, op.Complete) || sim.Syncs(op) && r.excused(pr, op, e)) || r.refusedThrough(pr.d.k, op)) {
		pr.lostBy = pr.op + 1
		if r.adopt.failedAt == nil {
			r.adopt.failedAt = map[int]bool{}
		}
		excused := r.excused(pr, op, pr.p.Errno)
		r.adopt.failedAt[pr.op] = !excused
		r.adopt.failed++
		if s := r.current(); s != nil && pr.lostMtime != 0 && !excused && r.adopt.err == nil {
			if a, _, _, ok := r.look(s, pr.ino); ok && a.Mtime <= pr.lostMtime {
				r.adopt.err = r.inodeErrorf(pr.ino, "client %d's %s failed as lost without committing its file's attributes, mtime %d", pr.client, appendOp(nil, pr.op, op), a.Mtime)
			}
		}
		return true
	}
	if r.adopt.err == nil {
		r.adopt.err = r.inodeErrorf(pr.ino, "client %d's %s through a handle whose writes a crash lost returned errno %d", pr.client, appendOp(nil, pr.op, op), pr.p.Errno)
	}
	pr.lost = false
	return false
}

// adoptedErr is the first break of invAdopted, checking at the end of the quiet time that every
// file handle each daemon's machine holds is one a process of its mount holds or let go of in a
// close whose RELEASE is not yet answered: one the kernel never took, as a resent OPEN's that its
// first send listed, would stay listed for the mount's life. The setup's handles are left out, as
// is one listed with no open, a RELEASE in hand at a crash: an adopting daemon runs no setup, so
// nothing releases them, where the kernel would resend its RELEASE.
func (r *fsRun) adoptedErr() error {
	if r.adopt.err != nil || !r.ended || !r.adopting {
		return r.adopt.err
	}
	for _, d := range r.ds {
		if d == nil || !d.n.Up() || d.g.m == nil {
			continue
		}
		for _, fh := range d.g.m.files {
			if h := d.g.m.handles[fh]; h.open != 0 && !d.setups[h.open] && !h.unheld && !d.mount.Closing(fh) && (r.procsUnseen || !slices.ContainsFunc(d.procs, func(pr *runProc) bool { return pr.p.Fh() == fh })) {
				return r.inodeErrorf(h.ino, "at the end daemon %d holds handle %d of node %#x, which no process holds", d.k, fh, h.ino)
			}
		}
	}
	return nil
}

// settle tells each adopting daemon its predecessor's incarnation is fenced once every device holds
// the table that raised it.
func (r *fsRun) settle() {
	for _, d := range r.ds {
		if d == nil || d.raised == 0 || !d.n.Up() || slices.ContainsFunc(r.devs[:], func(dv *devRep) bool { return dv.table < d.raised }) {
			continue
		}
		d.raised = 0
		d.n.Call(d.loop, func(ctx *core.Context, acts []core.Action) []core.Action {
			return d.pass(ctx, acts, func() {
				d.g.Settled()
				d.renew(false)
			})
		})
	}
}

// The adoption run with WRITEs buffered keeps its invariants: a successor fails each handle whose
// file had bytes its predecessor buffered, and a close that failed so promises close-to-open nothing.
func TestTheMountsAdoptionRunKeepsItsInvariantsWritingBack(t *testing.T) {
	var full fullTally
	run := func(seed uint64) {
		r := newDrawnRun(t, seed, plants{})
		r.adopting, r.writeBack = true, true
		if err := r.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		full.add(r)
	}
	seeds.Run(t, 1, 10, run)
	full.meet(t, 11, 1000, 1, 0, run)
}

// The write-back adoption run's found seeds, kept as regression runs.
func TestTheMountsAdoptionRunKeepsItsInvariantsWritingBackOnTheirFoundSeeds(t *testing.T) {
	for _, seed := range []uint64{40, 506, 2197, 2434} {
		r := newFSRun(t, seed, plants{})
		r.adopting, r.writeBack = true, true
		if err := r.run(); err != nil {
			t.Errorf("seed %d: %v", seed, err)
		}
	}
}

// The adoption run's found seeds, kept as regression runs: 10540 reads a file its owner freed under
// a fence the daemon had not taken, a READ past the first page failing ENOENT (issue #100); 276
// read over its node's write a page an open dropped while the write waited for its next page, read
// back old before the WRITE went out (issue #151).
func TestTheMountsAdoptionRunKeepsItsInvariantsOnTheirFoundSeeds(t *testing.T) {
	runFound(t, []uint64{400078, 1473, 10540, 276}, func(seed uint64) *fsRun {
		r := newFSRun(t, seed, plants{})
		r.adopting = true
		return r
	})
}

// The mount's run with every daemon crash whose mount was held adopted by its successor, half of
// them cutting a flush that writes the state: every invariant holds; the state lists every handle
// the kernel holds, and each one that lost acknowledged writes fails its next fsync or close
// with EIO, its close counting as failed. Over ten seeds 200 daemons adopt their mounts, 20
// crashes cut a state's flush and 20 calls fail as lost.
func TestTheMountsAdoptionRunKeepsItsInvariants(t *testing.T) {
	var adoptions, cuts, failed int
	var full fullTally
	run := func(seed uint64) {
		r := newDrawnRun(t, seed, plants{})
		r.adopting = true
		if err := r.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		adoptions, cuts, failed = adoptions+r.adopt.adoptions, cuts+r.adopt.cuts, failed+r.adopt.failed
		full.add(r)
	}
	seeds.Run(t, 1, 10, run)
	if !seeds.Meet(t, 11, 40, func() bool {
		return full.met(1000, 1, 0) && adoptions >= 200 && cuts >= 20 && failed >= 20
	}, run) {
		t.Fatalf("%d adoptions, %d crashes cut a state's flush, %d calls failed as lost, small disks: %+v", adoptions, cuts, failed, full)
	}
	t.Logf("%d adoptions, %d crashes cut a state's flush, %d calls failed as lost", adoptions, cuts, failed)
}

// Planted, a state written after the replies it guards leaves, at a crash between them, a handle
// the kernel holds that its successor does not know: it would never re-register the file, so its
// owner could free it under the handle.
func TestPlantedStateAfterRepliesFailsTheAdoptionRun(t *testing.T) {
	if n := seeds.For(47, 150); !seeds.Catch(t, nil, 1, n, func(seed uint64) (bool, error) {
		r := newFSRun(t, seed, plants{stateAfterReplies: true})
		r.adopting = true
		r.inv.Only(invAdopted)
		return breaks(r.run(), invAdopted)
	}) {
		t.Fatalf("none of %d seeds from 1 broke %q", n, invAdopted)
	}
}

// A writer whose close is in flight when its daemon dies, with writes past the committed size, takes
// their loss at that close, and the adoption run counts them lost, so a read on the node that no
// longer finds them breaks no invariant. Seed 368 of the adoption run read such a writer's bytes
// back as zeros after its close failed:
//  1. w opens f and writes 4464 bytes; the committed size stays 0.
//  2. w closes, and its FLUSH is in hand when the daemon dies: the state lists w's handle Lost.
//  3. The successor adopts the state; the resent FLUSH fails EIO, and w's close with it.
//  4. w opens f again and reads zeros over its bytes, the page a short READ left inside a size
//     another write on the node set.
func TestACloseInFlightAtAnAdoptionTakesItsWritesLoss(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
	s := sim.New(1, sim.DefaultSettings())
	hist := sim.NewHistory(s, 16)
	k := sim.NewMount(s.Time, hist)
	h.kernel(k, -1)
	tick := func() { s.Advance(s.Time() + 10) }
	w := k.Process(5)
	w.Open("f", 2)
	h.kernel(k, -1)
	tick()
	w.Write(0, words(9, 0, 4464))
	h.kernel(k, -1)
	tick()
	pr := &runProc{p: w, client: 5, closing: true, closed: w.Fh(), openAt: hist.Ops()[0].Invoke}
	w.Close()
	pr.op = len(hist.Ops()) - 1
	k.Read()
	st := h.m.Handles(nil)

	r := &fsRun{s: s, hist: hist, clients: 6, nodeOf: make([]int, 6)}
	r.listed(&daemon{r: r, procs: []*runProc{pr}, raised: 1}, st, nil)
	h.m = New(h.m.cfg)
	h.m.left = meta.SessionLease
	h.m.nextFh = 1 << 40
	h.m.adopt(st, &h.out)
	if err := k.Write(fuseproto.AppendResend(nil)); err != nil {
		t.Fatal(err)
	}
	h.kernel(k, -1)
	if w.Busy() || w.Errno != int32(EIO) {
		t.Fatalf("the close in flight at the adoption is busy %v, errno %d, want EIO", w.Busy(), w.Errno)
	}
	tick()
	w.Open("f", 0)
	h.kernel(k, -1)
	tick()
	read := hist.Invoke(5, [sim.OpWords]uint64{sim.FileRead | ino<<8, 1016, 1040})
	hist.Complete(read, [sim.OpWords]uint64{0, 1040, 1<<64 - 1, 1016})
	if err := cmp.Or(r.adopt.err, r.ownWrites()); err != nil {
		t.Fatalf("a read of zeros over writes whose close took their loss: %v", err)
	}
}

// dry hands the mount every request the kernel queued, as the frontend reads the device dry
// at an adoption, before a resume and a meta answer.
func (d *daemon) dry() {
	for fr, ok := d.mount.Read(); ok; fr, ok = d.mount.Read() {
		d.frames = append(d.frames, fr)
	}
	for _, fr := range d.frames {
		d.request(fr)
	}
	d.frames = d.frames[:0]
}

// request hands the mount a request the kernel queued, checking that it waits while the daemon's
// lease has lapsed, unless it is INIT or a frame the codec does not decode, such as a newer
// kernel's COPY_FILE_RANGE_64, which the mount answers from its header alone.
func (d *daemon) request(fr []byte) {
	n := len(d.g.waiting)
	if err := d.g.Request(d.ctx, d.realtime(), fr, &d.out); err != nil {
		panic(err)
	}
	if d.left() == 0 && len(d.g.waiting) == n && fuseproto.Opcode(binary.LittleEndian.Uint32(fr[4:])) != fuseproto.OpInit &&
		fuseproto.Decode(fr, new(fuseproto.Request)) == nil && d.r.servedErr == nil {
		d.r.servedErr = fmt.Errorf("daemon %d served request %d of session %d with no lease left", d.k, binary.LittleEndian.Uint64(fr[8:]), d.g.session)
	}
}

// A daemon whose pass a crash cut says so in the run's dump, with how many of its state and frame writes went out
// before the crash: a check failing on such a pass blames the crash, which adopt296 needed a print to learn.
func TestTheDumpOfACutPassSaysSo(t *testing.T) {
	d := &daemon{adoptState: adoptState{cutDone: true, cutAfter: 2}}
	if got := string(d.head(nil)); !strings.HasSuffix(got, " pass cut after 2 writes\n") {
		t.Fatalf("a cut daemon's line is %q", got)
	}
	d = &daemon{adoptState: adoptState{adoptsCut: true, cutBefore: 1}}
	if got := string(d.head(nil)); !strings.HasSuffix(got, " adopted a pass cut after 1 writes\n") {
		t.Fatalf("the line of a cut daemon's successor is %q", got)
	}
}

// fence fences d's session: half the time the daemon takes a new one at once and tend hands the
// devices the table after, half of those times up to fenceLag later, and half the time tend hands
// the devices the table first, and one time in four the replicas too, and the daemon takes a new
// session up to takeLag past ClientRetryAfter, or one time in four past the fence, half of those times at an open's registration
// in flight, or once an owner refuses the old session as fenced, if either comes first.
func (r *fsRun) fence(d *daemon) {
	r.version++
	r.tape.Record(0, 0, d.k, "the control plane fences daemon %d's session %d", d.k, d.live)
	d.live = 0
	if r.rng.Chance(1, 2) {
		if d.takeAt == 0 {
			r.untaken[d.k] = append(r.untaken[d.k], [2]core.Tick{r.s.Time(), 0})
			wait := chunkstore.ClientRetryAfter
			if r.rng.Chance(1, 4) {
				wait = 0
			}
			d.takeAt = r.s.Time() + 1 + wait + core.Tick(r.rng.Below(uint64(takeLag)))
			d.takeOnOpen, d.ownersFirst = r.rng.Chance(1, 2), r.rng.Chance(1, 4)
		}
		return
	}
	if r.rng.Chance(1, 2) && r.tableAt <= r.s.Time() {
		r.tableAt = r.s.Time() + 1 + core.Tick(r.rng.Below(uint64(fenceLag)))
	}
	r.take(d)
}

// opener is a process that holds only its request's credentials, in the call its kernel has it in: an io_uring's can't be
// told. After a call that began before the daemon adopted the mount it can, or the runs would meet the one loss that
// docs/operator/concepts/guarantees.md leaves: such a daemon may not know that a part of the call failed, and cuts as asked.
func (d *daemon) opener(p Opener) *Creds {
	switch adopted, ring, undoing := d.mount.Undoing(p.PID); {
	case undoing && ring && !adopted:
		return &Creds{Call: CallUnknown}
	case undoing:
		return &Creds{Call: CallWrite}
	}
	return &Creds{Call: CallTruncate}
}

// evict fences d's session: at once, or in a run that purges and in one whose steps the recall model
// checks as the control plane does, once the daemon, cut off from renewing until past its lease's
// end, has let its lease run out, since a drain that ends at the fence, and the model, rely on the
// fenced daemon committing nothing after it.
func (r *fsRun) evict(d *daemon) {
	if !r.purging && r.conform == nil {
		r.fence(d)
		return
	}
	d.cutUntil = max(d.cutUntil, r.s.Time()+runLease+1+core.Tick(r.rng.Below(uint64(maxCut-runLease))))
	d.fenceLapse = true
}

// purges reports whether the shard's leader runs its purger: from the run's first settle or cut on, but not
// while a daemon has yet to take the next session after one fenced before its lease ended. A control
// plane fences none so early, and that daemon would serve the zeros of the purges of files it has open.
func (r *fsRun) purges() bool {
	return r.purging && !slices.ContainsFunc(r.ds, func(d *daemon) bool { return d != nil && d.live == 0 && !d.lapseFenced })
}

// endFences ends the fence windows of client node k still open: its daemon has a new session.
func (r *fsRun) endFences(k int) {
	for i := range r.untaken[k] {
		if u := &r.untaken[k][i]; u[1] == 0 {
			u[1] = r.s.Time()
		}
	}
}
