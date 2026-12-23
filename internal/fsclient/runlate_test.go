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

// syncFailed reports whether an fsync of ino on daemon k's node, but for the op at not, that failed
// or has not returned ran at any time in [from, to], or, whole, wholly after from and by to: one the end of
// a session fails as it takes the writes reports no loss.
func (r *fsRun) syncFailed(k int, ino uint64, from, to core.Tick, not int, whole bool) bool {
	for i, op := range r.hist.Ops() {
		if i == not || op.Input[0] != sim.FileFsync|ino<<8 || r.nodeOf[op.Client] != k || op.Done && op.Output[0] == 0 {
			continue
		}
		if whole && op.Done && op.Invoke > from && op.Complete <= to || !whole && op.Invoke <= to && (!op.Done || op.Complete >= from) {
			return true
		}
	}
	return false
}

// lostGone reports whether pr's node may have cut pr's file to no bytes, or removed it, at any time in
// [from, to], with which the lost bytes are in the file no more.
func (r *fsRun) lostGone(pr *runProc, from, to core.Tick) bool {
	return slices.ContainsFunc(r.gaps[pr.name], func(g [2]core.Tick) bool { return g[0] <= to && (g[1] == 0 || g[1] >= from) }) ||
		slices.ContainsFunc(r.hist.Ops(), func(op sim.Op) bool {
			return op.Input[0] == sim.FileTruncate|pr.ino<<8 && op.Input[1] == 0 && r.nodeOf[op.Client] == pr.d.k && op.Invoke <= to && (!op.Done || op.Complete >= from)
		})
}

// lateOwed reports whether pr's last call, an fsync, must fail with a loss of before its handle's
// open: no fsync of the file on the node reported the loss before that open returned, nor did an
// earlier one of the handle's.
func (r *fsRun) lateOwed(pr *runProc) (core.Tick, bool) {
	ops, at := r.hist.Ops(), core.Tick(0)
	for i := pr.op - 1; i >= 0 && ops[i].Invoke >= pr.openedAt; i-- {
		if ops[i].Client == pr.client && ops[i].Input[0]&0xff == sim.FileFsync && ops[i].Output[0] != 0 {
			return 0, false
		}
	}
	for _, t := range r.adopt.lossAt[pr.d.k][pr.ino] {
		if t < pr.openAt && !within(r.aborts[pr.d.k], t, pr.openAt) {
			at = t
		}
	}
	return at, at != 0 && !r.lostGone(pr, at, pr.openedAt) && !r.syncFailed(pr.d.k, pr.ino, at, pr.openedAt, pr.op, false)
}

// lossPending reports whether op i, on ino on daemon k's node, may fail with a loss no fsync reported:
// the machine held one at some time in [from, by], and by the history no fsync had failed with it.
func (r *fsRun) lossPending(k int, ino uint64, from, by core.Tick, i int) bool {
	return slices.ContainsFunc(r.adopt.unreported[k][ino], func(w [2]core.Tick) bool {
		return overlaps(w, from, by) && !r.syncFailed(k, ino, w[0], from, i, true)
	})
}

// invLossUnread is lateRead's.
const invLossUnread = "a handle opened after a write of its file was lost reads none of its bytes until an fsync of the file on its node reported the loss"

// lateRead checks pr's last call, if a read or copy that returned bytes through a direct handle,
// whose every read the daemon answers, or a read of none through a cached one, for which the kernel
// asks the size once the attributes of before the loss expired, against the losses of before its open. A cut or removal of
// the file since ends the failing of its reads.
func (r *fsRun) lateRead(pr *runProc) {
	if pr.op >= len(r.hist.Ops()) || pr.p.Errno != 0 || pr.ino == 0 || r.unreadErr != nil {
		return
	}
	op := r.hist.Ops()[pr.op]
	kind, since := op.Input[0]&0xff, pr.openAt
	switch {
	case op.Client != pr.client:
		return
	case pr.direct && op.Output[1] > 0 && (kind == sim.FileRead || kind == sim.FileMapRead):
	case !pr.direct && op.Output[1] == 0 && kind == sim.FileRead:
		since = min(since, max(op.Invoke, cacheTime)-cacheTime)
	default:
		return
	}
	for _, t := range r.adopt.lossAt[pr.d.k][pr.ino] {
		if t < since && !within(r.aborts[pr.d.k], t, pr.openAt) && !r.syncFailed(pr.d.k, pr.ino, t, op.Complete, pr.op, false) && !r.lostGone(pr, t, op.Complete) {
			r.unreadErr = r.inodeErrorf(pr.ino, "client %d's %s returned bytes though a write of its file was lost at %d, before its open at %d, and no fsync reported it", pr.client, appendOp(nil, pr.op, op), t, pr.openAt)
			return
		}
	}
}

// lateReported checks pr's last call, if an fsync that returned 0, against the losses of before its
// handle's open.
func (r *fsRun) lateReported(pr *runProc) {
	if pr.op >= len(r.hist.Ops()) || pr.p.Errno != 0 || pr.ino == 0 || r.lossErr != nil {
		return
	}
	op := r.hist.Ops()[pr.op]
	if op.Client != pr.client || op.Input[0]&0xff != sim.FileFsync {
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
