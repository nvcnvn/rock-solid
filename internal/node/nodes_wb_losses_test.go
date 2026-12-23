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

// mayEIO reports whether op may fail EIO: once node 4 took a new session since the handle opened, or
// while node 4's locker relied on a lock of a session it left.
func (pr *wbProc) mayEIO(op sim.Op) bool {
	return pr.w.relied(op) || slices.ContainsFunc(pr.w.takenAt[1:], func(t core.Tick) bool { return t >= pr.openAt && t <= op.Complete })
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
