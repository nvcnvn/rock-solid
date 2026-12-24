package node

import (
	"encoding/binary"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// failLaterReads has m's daemon answer EIO, of a file it holds no loss of, to the READs that fails picks of those whose
// process has bytes of the same read already.
func (m *swarmMount) failLaterReads(fails func() bool) {
	toFail := map[uint64]bool{}
	m.asked = func(fr []byte) {
		var r fuseproto.Request
		if fuseproto.Decode(fr, &r) == nil && r.Opcode == fuseproto.OpRead && m.reading(r.PID) && !m.holdsLoss(r.NodeID) && fails() {
			toFail[r.Unique] = true
		}
	}
	m.answers = func(frame []byte) []byte {
		u := binary.LittleEndian.Uint64(frame[8:])
		if !toFail[u] {
			return frame
		}
		delete(toFail, u)
		errno := -int32(fsclient.EIO)
		b := binary.LittleEndian.AppendUint32(binary.LittleEndian.AppendUint32(nil, 16), uint32(errno))
		return binary.LittleEndian.AppendUint64(b, u)
	}
}

func (m *swarmMount) reading(pid uint32) bool {
	return slices.ContainsFunc(m.procs, func(p *swarmProc) bool { return p.client == pid && len(p.p.Data) > 0 })
}

func (m *swarmMount) holdsLoss(ino uint64) bool {
	return slices.ContainsFunc(m.g.Unreported(nil), func(l fsclient.Unreported) bool { return l.Ino == ino })
}

// stoppedRead is a run in which a process of the second mount reads a file of 16 pages, one READ each. The kernel has
// the first page, and
//   - lost: another process there writes a page, which its daemon holds and answers; the daemon is killed, and the next one
//     answers the READ then out with EIO, as the file lost a write;
//   - else: the daemon answers a later READ with EIO, though it lost nothing.
//
// The kernel returns the page it has and no error either way, as read(2) does once it copied bytes. The
// run has taken the call by its rule.
func stoppedRead(t *testing.T, job int, name string, lost bool, before func(w *swarmRun)) *swarmRun {
	t.Helper()
	d := swarmDraw{writeBack: swarmWriteBack}
	for i := range d.jobs {
		d.jobs[i] = job
	}
	w := handOnRun(t, d)
	m := w.mounts[1]
	q, p := m.procs[0], m.procs[1]
	call := func(p *swarmProc, what string, c func(p *sim.Process)) {
		t.Helper()
		if err := w.do(p, setupWithin, what, c); err != nil {
			t.Fatal(err)
		}
	}
	if job == jobFile {
		call(p, "open to fill", func(p *sim.Process) { p.Open(name, flagsWrite) })
		call(p, "fill", func(p *sim.Process) { p.Write(0, wbWords(1, 0, swarmPages*sim.PageSize)) })
		call(p, "close", (*sim.Process).Close)
	}
	call(p, "writer's open", func(p *sim.Process) { p.Open(name, flagsWrite) })
	// The heartbeat after a write brings the room to buffer as many bytes again.
	call(p, "first write", func(p *sim.Process) { p.Write(0, wbWords(1, 0, swarmPages*sim.PageSize)) })
	if !w.until(setupWithin, func() bool { grant, _, _ := m.sr.nl.N.Grants().Granted(runPool); return grant > 0 }) {
		t.Fatal("the mount got no room to buffer")
	}
	call(p, "first fsync", (*sim.Process).Fsync)
	m.kern.DropCache(w.inos[name])
	call(q, "reader's open", func(p *sim.Process) { p.Open(name, flagsRead) })
	if !q.took(len(w.hist.Ops()) - 1) {
		t.Fatal(w.err)
	}
	q.sync = syncProc{checked: true}
	f := &w.syncs[0]
	for i := range f.settled {
		f.settled[i] = 1
	}
	f.settledAt = 1
	if before != nil {
		before(w)
	}
	if !lost {
		m.failLaterReads(func() bool { return true })
	}
	read := len(w.hist.Ops())
	q.p.Read(0, swarmPages*sim.PageSize)
	m.drain()
	if lost {
		if !w.until(callsWithin, func() bool { return len(q.p.Data) > 0 }) {
			t.Fatal("the read never got its first page")
		}
		f.ids = max(f.ids, 2)
		call(p, "write", func(p *sim.Process) { p.Write(8*sim.PageSize, wbWords(2, 8*sim.PageSize, sim.PageSize)) })
		w.killOnce(t, m, q.p, 1_000_000, func() bool { return true })
	}
	if !w.until(callsWithin, func() bool { return !q.p.Busy() }) {
		t.Fatal("the read never returned")
	}
	if n := len(q.p.Data); q.p.Errno != 0 || n == 0 || n >= swarmPages*sim.PageSize {
		t.Fatalf("the read returns errno %d and %d bytes, want a part of the file and no error", q.p.Errno, n)
	}
	q.took(read)
	return w
}

// A read that stops at a page whose READ fails returns the pages before it with no error. The run takes it as the
// failure it is: a write lost with its daemon excuses it.
func TestAReadStoppedShortByALostWriteIsExcused(t *testing.T) {
	for job, name := range map[int]string{jobSync: swarmSyncName + "0", jobFile: swarmFileName + "0"} {
		if w := stoppedRead(t, job, name, true, nil); w.err != nil || w.excused != 1 {
			t.Errorf("%s: %d calls are excused, and the run ends with %v", jobNamesOf[job], w.excused, w.err)
		}
	}
}

// With nothing lost, a read that stops short fails the run in each job that reads.
func TestAReadStoppedShortWithNoLossFailsTheSwarmRun(t *testing.T) {
	for job, name := range map[int]string{jobSync: swarmSyncName + "0", jobFile: swarmFileName + "0"} {
		if w := stoppedRead(t, job, name, false, nil); w.err == nil || !strings.Contains(w.err.Error(), "fails EIO, its mount in one session") {
			t.Errorf("%s: the run ends with %v", jobNamesOf[job], w.err)
		}
	}
}

// What an excused read returned before it stopped is still checked against what an fsync answered.
func TestAReadStoppedShortOfOldBytesFailsTheSwarmRun(t *testing.T) {
	w := stoppedRead(t, jobSync, swarmSyncName+"0", true, func(w *swarmRun) { w.syncs[0].ids, w.syncs[0].settled[0] = 5, 5 })
	if w.err == nil || !strings.Contains(w.err.Error(), "offset 0 holds") {
		t.Errorf("the run ends with %v", w.err)
	}
}
