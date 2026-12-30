package node

import (
	"encoding/binary"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// lossWindows is, by inode, the windows in which a mount held a loss of it no fsync reported to every
// handle, the last one's end 0 while it does.
type lossWindows struct {
	lossIn map[uint64][][2]core.Tick
	found  []fsclient.Unreported
}

// wbLosses is node 4's mount's lossWindows.
type wbLosses struct {
	lossWindows
	// failReads plants an EIO on every READ of a file the mount holds no loss of, once node 4 took a new
	// session: those of toFail.
	failReads bool
	toFail    map[uint64]bool
	// droppedAt is when the end of node 4's session last took acknowledged writes of an inode.
	droppedAt map[uint64]core.Tick
}

// see notes the losses mount g holds at now.
func (w *lossWindows) see(g *fsclient.Mount, now core.Tick) {
	w.found = slices.DeleteFunc(g.Unreported(w.found[:0]), func(l fsclient.Unreported) bool { return l.Fh == fsclient.Told })
	for ino, ws := range w.lossIn {
		if last := &ws[len(ws)-1]; last[1] == 0 && !slices.ContainsFunc(w.found, func(l fsclient.Unreported) bool { return l.Ino == ino }) {
			last[1] = now
		}
	}
	for _, l := range w.found {
		if ws := w.lossIn[l.Ino]; len(ws) == 0 || ws[len(ws)-1][1] != 0 {
			if w.lossIn == nil {
				w.lossIn = map[uint64][][2]core.Tick{}
			}
			w.lossIn[l.Ino] = append(ws, [2]core.Tick{now, 0})
		}
	}
}

// lossHeld reports whether op, a call on ino, ran while the mount held a loss of it.
func (l *lossWindows) lossHeld(ino uint64, op sim.Op) bool {
	return slices.ContainsFunc(l.lossIn[ino], func(w [2]core.Tick) bool { return w[0] <= op.Complete && (w[1] == 0 || w[1] >= op.Invoke) })
}

// noteDropped notes the files whose writes a session's end takes, as the mount is about to be handed session id.
func (w *wbRun) noteDropped(id uint64) {
	if id == 0 || w.g.Session() == 0 || id == w.g.Session() {
		return
	}
	told := w.g.Unreported(nil)
	for _, h := range w.g.Handles(nil) {
		if h.Lost && !slices.Contains(told, fsclient.Unreported{Ino: h.Ino, Fh: fsclient.Told}) {
			if w.droppedAt == nil {
				w.droppedAt = map[uint64]core.Tick{}
			}
			w.droppedAt[h.Ino] = w.s.Time()
		}
	}
}

// silent reports whether op, a read or an fsync that succeeded, passed over the loss of a session's end before
// its handle's open: no fsync of the file had failed since.
func (pr *wbProc) silent(op sim.Op, kind uint64) bool {
	at := pr.w.droppedAt[pr.ino]
	if at == 0 || pr.openAt <= at || op.Output[0] != 0 || kind != sim.FileFsync && (kind != sim.FileRead || op.Output[1] == 0) {
		return false
	}
	return !slices.ContainsFunc(pr.w.hist.Ops(), func(o sim.Op) bool {
		return o.Input[0] == sim.FileFsync|pr.ino<<8 && (!o.Done || o.Output[0] != 0 && o.Complete >= at) && o.Invoke <= op.Complete
	})
}

// mayEIO reports whether op may fail EIO: once node 4 took a new session since the handle opened, or
// while node 4's locker relied on a lock of a session it left.
func (pr *wbProc) mayEIO(op sim.Op) bool {
	return pr.w.relied(op) || slices.ContainsFunc(pr.w.takenAt[1:], func(t core.Tick) bool { return t >= pr.openAt && t <= op.Complete })
}

// dropsAttrs reports whether op's attribute request failed EIO as node 4 resumed from a stop during op and its file's attributes were
// dropped: the mount drops the kernel's then, and an older request's answer would have the kernel read on with old pages (Mount.Resumed).
func (pr *wbProc) dropsAttrs(op sim.Op) bool {
	return pr.p.AttrErrno == int32(fsclient.EIO) && pr.p.AttrDropped && slices.ContainsFunc(pr.w.woke, func(t core.Tick) bool { return t >= op.Invoke && t <= op.Complete })
}

// seeRead notes request fr if it is a READ failReads fails.
func (w *wbRun) seeRead(fr []byte) {
	ws := w.lossIn[binary.LittleEndian.Uint64(fr[16:])]
	if w.failReads && len(w.takenAt) > 1 && fuseproto.Opcode(binary.LittleEndian.Uint32(fr[4:])) == fuseproto.OpRead && (len(ws) == 0 || ws[len(ws)-1][1] != 0) {
		if w.toFail == nil {
			w.toFail = map[uint64]bool{}
		}
		w.toFail[binary.LittleEndian.Uint64(fr[8:])] = true
	}
}

// failRead is reply frame, or the EIO failReads plants in its place.
func (w *wbRun) failRead(frame []byte) []byte {
	u := binary.LittleEndian.Uint64(frame[8:])
	if !w.toFail[u] {
		return frame
	}
	delete(w.toFail, u)
	errno := -int32(fsclient.EIO)
	b := binary.LittleEndian.AppendUint32(binary.LittleEndian.AppendUint32(nil, 16), uint32(errno))
	return binary.LittleEndian.AppendUint64(b, u)
}

// Planted, a READ that fails EIO though the mount holds no loss of its file fails the write-back run,
// also once node 4's session ended, which loses other files' writes.
func TestAReadFailingWithNoLossHeldFailsTheWriteBackRun(t *testing.T) {
	for seed := uint64(wbFirstSeed); seed < wbFirstSeed+wbSeeds; seed++ {
		w := newWbRun(t, seed)
		w.endPause, w.failReads = 2*meta.SessionLease, true
		if _, err := w.run(); err != nil && strings.Contains(err.Error(), invWbErrno) {
			t.Logf("seed %d: %v", seed, err)
			return
		}
	}
	t.Errorf("no planted run of seeds %d to %d broke %q", wbFirstSeed, wbFirstSeed+wbSeeds-1, invWbErrno)
}

// Planted, a mount that notes no loss as its session ends lets a handle opened since read the bytes from before
// it, or sync clean: the write-back run fails, as nothing excuses that silence.
func TestASessionsEndThatNotesNoLossFailsTheWriteBackRun(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	if !seeds.Catch(t, &budget, 5, seeds.For(10, 20), func(seed uint64) (bool, error) {
		w := newWbRun(t, seed)
		w.endPause = 2 * meta.SessionLease
		w.g.PlantLeftForgetsLoss()
		_, err := w.run()
		return err != nil && strings.Contains(err.Error(), "passes over"), err
	}) {
		t.Error("no planted run failed")
	}
}

// A loss of a file excuses the EIO of a read, and of the fsync that reports it, through a handle opened since the
// session's end that took the writes, while the mount holds it, and of nothing else: seed 67715006 of
// TestAStoppedClientProcessResumesWithItsLocksLeft failed at such an fsync.
func TestALossHeldExcusesAReadAndAnFsyncBesideItAlone(t *testing.T) {
	w := newWbRun(t, 1)
	pr := w.procs[0]
	pr.ino, pr.openAt, pr.p.Errno = 5, 200, int32(fsclient.EIO)
	w.takenAt = []core.Tick{1, 100}
	w.lossIn = map[uint64][][2]core.Tick{5: {{100, 300}}, 6: {{100, 0}}}
	for _, c := range []struct {
		kind             uint64
		invoke, complete core.Tick
		want             bool
	}{
		{sim.FileFsync, 300, 310, true}, {sim.FileRead, 250, 260, true},
		{sim.FileFsync, 301, 310, false}, {sim.FileRead, 301, 310, false},
		{sim.FileClose, 250, 260, false}, {sim.FileWrite, 250, 260, false},
	} {
		op := sim.Op{Input: [sim.OpWords]uint64{c.kind | 5<<8, 0, 8}, Invoke: c.invoke, Complete: c.complete, Done: true}
		if got := pr.excused(op, c.kind); got != c.want {
			t.Errorf("call %d from %d to %d is excused: %v, want %v", c.kind, c.invoke, c.complete, got, c.want)
		}
	}
}
