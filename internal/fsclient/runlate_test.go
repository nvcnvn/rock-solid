package fsclient

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// lostAgain notes that acknowledged writes to ino were lost on daemon k's node now, but for a flush a device
// refused once that daemon had crashed: its mount ended, or its successor finds the loss (listed).
func (r *fsRun) lostAgain(k int, ino uint64) {
	if k < len(r.ds) && !r.ds[k].n.Up() {
		return
	}
	if r.adopt.lossAt[k] == nil {
		r.adopt.lossAt[k] = map[uint64][]core.Tick{}
	}
	r.adopt.lossAt[k][ino] = append(r.adopt.lossAt[k][ino], r.s.Time())
}

// unsaved is the files whose acknowledged writes the end of d's session takes.
func (d *daemon) unsaved() (inos []uint64) {
	if d.g.m == nil || d.session == d.g.m.cfg.Session {
		return nil
	}
	for ino, n := range d.g.m.nodes {
		if unsaved(n) {
			inos = append(inos, ino)
		}
	}
	return inos
}

// syncFailed reports whether an fsync of ino on daemon k's node, but for the op at not, that failed
// or has not returned ran at any time in [from, to], or, whole, wholly inside it. Not whole, it asks who
// may have reported a loss, so a write counts too that synced and failed, or that has not returned.
func (r *fsRun) syncFailed(k int, ino uint64, from, to core.Tick, not int, whole bool) bool {
	for i, op := range r.hist.Ops() {
		synced := op.Input[0] == sim.FileWrite|ino<<8 && !whole && (!op.Done || sim.Syncs(op))
		if i == not || op.Input[0] != sim.FileFsync|ino<<8 && !synced || r.nodeOf[op.Client] != k || op.Done && op.Output[0] == 0 {
			continue
		}
		if whole && op.Done && op.Invoke >= from && op.Complete <= to || !whole && op.Invoke <= to && (!op.Done || op.Complete >= from) {
			return true
		}
	}
	return false
}

// lostGone reports whether pr's node may have cut pr's file to no bytes at any time in [from, to], with which
// the lost bytes are in the file no more. A removal of its name excuses nothing: pr has it open.
func (r *fsRun) lostGone(pr *runProc, from, to core.Tick) bool {
	return slices.ContainsFunc(r.hist.Ops(), func(op sim.Op) bool {
		return op.Input[0] == sim.FileTruncate|pr.ino<<8 && op.Input[1] == 0 && r.nodeOf[op.Client] == pr.d.k && op.Invoke <= to && (!op.Done || op.Complete >= from)
	})
}

// told reports whether an fsync, or a write that syncs, of pr's before its last call failed since it opened its file.
func (r *fsRun) told(pr *runProc) bool {
	ops := r.hist.Ops()
	for i := pr.op - 1; i >= 0 && ops[i].Invoke >= pr.openedAt; i-- {
		if ops[i].Client == pr.client && (ops[i].Input[0]&0xff == sim.FileFsync || sim.Syncs(ops[i])) && ops[i].Output[0] != 0 {
			return true
		}
	}
	return false
}

// lateOwed reports whether pr's last call, an fsync, a read or a copy, must fail with a loss of before
// its handle's open: no fsync of the file on the node reported the loss before that open returned, nor
// did an earlier one of the handle's, and the lost bytes are in the file still.
func (r *fsRun) lateOwed(pr *runProc) (core.Tick, bool) {
	at := core.Tick(0)
	if r.told(pr) {
		return 0, false
	}
	for _, t := range r.adopt.lossAt[pr.d.k][pr.ino] {
		if t < pr.openAt && !within(r.aborts[pr.d.k], t, pr.openAt) {
			at = t
		}
	}
	return at, at != 0 && !r.lostGone(pr, at, r.hist.Ops()[pr.op].Complete) && !r.syncFailed(pr.d.k, pr.ino, at, pr.openedAt, pr.op, false)
}

// lossPending reports whether op i, on ino on daemon k's node, may fail with a loss no fsync reported:
// the machine held one at some time in [from, by], and by the history no fsync had failed with it. One called at the instant
// the machine lost the writes may report an older loss, its call having come first.
func (r *fsRun) lossPending(k int, ino uint64, from, by core.Tick, i int) bool {
	return slices.ContainsFunc(r.adopt.unreported[k][ino], func(w [2]core.Tick) bool {
		return overlaps(w, from, by) && !r.syncFailed(k, ino, w[0]+1, from, i, true)
	})
}

// toldTwice reports whether pr's last sync since its open is a write whose error may not have been its
// handle's report, so that the next fails too: one through a direct handle (lostToWrite), or one that a fault failed
// by itself, or a full disk where the write stood for the report of a crash's loss (lostCall); or one that returned the
// bytes before a WRITE of its that failed (dropsError), if its file lost writes while it ran.
func (r *fsRun) toldTwice(pr *runProc, errno int32) bool {
	ops := r.hist.Ops()
	for i := pr.op - 1; i >= 0 && ops[i].Invoke >= pr.openedAt; i-- {
		op := ops[i]
		switch fsync := op.Input[0]&0xff == sim.FileFsync; {
		case op.Client != pr.client || !fsync && !sim.Syncs(op):
		case op.Output[0] != 0:
			return !fsync && (pr.direct || r.faulted(pr.d.k, op.Invoke, op.Complete) || pr.lostBy == i+1 && op.Output[0] == uint64(ENOSPC) && r.refusedThrough(pr.d.k, op))
		default:
			return errno == int32(EIO) && pr.dropsError(op) && within(r.adopt.lossAt[pr.d.k][pr.ino], op.Invoke, op.Complete)
		}
	}
	return false
}

// invLossUnread is lateRead's.
const invLossUnread = "a handle opened after a write of its file was lost reads none of its bytes until an fsync of its own reported the loss, or, of the file on its node, one before its open"

// lateRead checks pr's last call, if a read or copy that returned bytes through a direct handle,
// whose every read the daemon answers, against the losses of before its open.
func (r *fsRun) lateRead(pr *runProc) {
	if pr.op >= len(r.hist.Ops()) || pr.p.Errno != 0 || pr.ino == 0 || !pr.direct || r.unreadErr != nil {
		return
	}
	op := r.hist.Ops()[pr.op]
	if kind := op.Input[0] & 0xff; op.Client != pr.client || kind != sim.FileRead && kind != sim.FileMapRead || op.Output[1] == 0 {
		return
	}
	if at, owed := r.lateOwed(pr); owed {
		r.unreadErr = r.inodeErrorf(pr.ino, "client %d's %s returned %d bytes though a write of its file was lost at %d, before its open at %d, and no fsync told it", pr.client, appendOp(nil, pr.op, op), op.Output[1], at, pr.openAt)
	}
}

// lateReported checks pr's last call, if an fsync or a write that syncs that returned 0, against the losses of before its
// handle's open.
func (r *fsRun) lateReported(pr *runProc) {
	if pr.op >= len(r.hist.Ops()) || pr.p.Errno != 0 || pr.ino == 0 || r.lossErr != nil {
		return
	}
	op := r.hist.Ops()[pr.op]
	if op.Client != pr.client || op.Input[0]&0xff != sim.FileFsync && !sim.Syncs(op) {
		return
	}
	if at, owed := r.lateOwed(pr); owed {
		r.lossErr = r.inodeErrorf(pr.ino, "client %d's %s returned though a write of its file was lost at %d, before its open at %d, and no fsync reported it", pr.client, appendOp(nil, pr.op, op), at, pr.openAt)
	}
}

// A device that refuses a flush of a daemon that crashed since charges its node's next mount with no loss:
// in seeds 537 and 915 of the truncate run that mount's fsync, right to return 0, broke the invariant.
func TestARefusalAfterItsDaemonCrashedIsNoLossOfTheNextMount(t *testing.T) {
	r := newFSRun(t, 1, plants{})
	r.lostAgain(0, 5)
	r.s.CrashRandom(r.ds[0].n.ID())
	r.lostAgain(0, 6)
	if got := r.adopt.lossAt[0]; len(got[5]) != 1 || len(got[6]) != 0 {
		t.Fatalf("losses noted %v, want inode 5's alone, from before the crash", got)
	}
}

// An fsync called at the instant its file's writes are lost may fail with an older loss, so a read through a later handle may fail with the new one:
// state in, a loss no fsync reported since 1000, and an fsync that failed; state out, the read's EIO excused if the fsync was
// called at 1000, and not if after it.
func TestAnFsyncAsOldAsALossMayReportAnOlderOne(t *testing.T) {
	const ino = 5
	for _, at := range []core.Tick{1000, 1001} {
		r := &fsRun{s: sim.New(1, sim.DefaultSettings()), nodeOf: []int{0}}
		r.adopt.unreported[0] = map[uint64][][2]core.Tick{ino: {{1000, 0}}}
		r.hist = sim.NewHistory(r.s, 1)
		r.s.Advance(at)
		i := r.hist.Invoke(0, [sim.OpWords]uint64{sim.FileFsync | ino<<8})
		r.hist.Complete(i, [sim.OpWords]uint64{uint64(ENOSPC)})
		if got := r.lossPending(0, ino, 2000, 2000, -1); got != (at == 1000) {
			t.Errorf("an fsync called at %d: the loss may still be told %t", at, got)
		}
	}
}

// Planted, a handle opened after a loss that takes none of it lets its fsync return 0 with the loss
// reported to nobody.
func TestALateHandlesCleanFsyncFailsTheMountsRun(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	for name, adopting := range map[string]bool{"refused": false, "crashed": true} {
		if !seeds.Catch(t, &budget, 0, seeds.For(40, 59), func(seed uint64) (bool, error) {
			r := newFSRun(t, seed, plants{lateFsyncClean: true})
			r.writeBack, r.adopting = true, adopting
			r.inv.Only(invLossReported)
			return breaks(r.run(), invLossReported)
		}) {
			t.Errorf("%s: the scan from seed 0 broke no %q", name, invLossReported)
		}
	}
}
