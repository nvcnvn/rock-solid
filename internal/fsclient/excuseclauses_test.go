package fsclient

import (
	"encoding/binary"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// The mixed run excuses another client's write failing EIO only from a lock call that failed EIO
// across an adoption, whose state listed the lock, and then a new session, until its process's
// close returns.
func TestAChangeIsExcusedOnlyWhileAnUnansweredGrantMayBeLeft(t *testing.T) {
	const ino = 0x1c2
	held := Lock{Ino: ino, Owner: 1}
	for _, c := range []struct {
		name          string
		lock          Lock
		adopt, take   core.Tick
		errno         int32
		closed, wants bool
	}{
		{"an adoption, then a session", held, 12, 15, int32(EIO), false, true},
		{"no adoption", held, 0, 15, int32(EIO), false, false},
		{"no new session", held, 12, 0, int32(EIO), false, false},
		{"the session before the adoption", held, 15, 12, int32(EIO), false, false},
		{"the adoption before the call", held, 5, 15, int32(EIO), false, false},
		{"refused as another holds it", held, 12, 15, int32(EAGAIN), false, false},
		{"closed since", held, 12, 15, int32(EIO), true, false},
		{"not granted before the adoption", Lock{}, 12, 15, int32(EIO), false, false},
		{"another process's lock granted", Lock{Ino: ino, Owner: 3}, 12, 15, int32(EIO), false, false},
		{"a lock of another file granted", Lock{Ino: ino + 1, Owner: 1}, 12, 15, int32(EIO), false, false},
	} {
		r := &fsRun{s: sim.New(1, sim.DefaultSettings()), clients: 2, nodeOf: []int{0, 0}, mix: &mixRun{}, reps: [3]*metaRep{{}, {}, {}}}
		r.hist = sim.NewHistory(r.s, 16)
		d := &daemon{r: r}
		r.ds = []*daemon{d}
		call := func(client uint32, in [sim.OpWords]uint64, errno int32) sim.Op {
			r.s.Advance(r.s.Time() + 10)
			i := r.hist.Invoke(client, in)
			r.s.Advance(r.s.Time() + 10)
			r.hist.Complete(i, [sim.OpWords]uint64{uint64(errno)})
			return r.hist.Ops()[i]
		}
		locker := &runProc{d: d, p: &sim.Process{}, client: 0, open: true, ino: ino, op: 1 << 30}
		writer := &runProc{d: d, p: &sim.Process{}, client: 1, open: true, ino: ino, op: 1 << 30, openAt: 30}
		d.procs = []*runProc{locker, writer}
		if c.adopt > 0 {
			r.adopt.all[0] = append(r.adopt.all[0], adoption{c.adopt, []Lock{c.lock}})
		}
		if c.take > 0 {
			r.takes[0] = append(r.takes[0], c.take)
		}
		call(0, [sim.OpWords]uint64{sim.FileLock | ino<<8, 1}, c.errno)
		if c.closed {
			call(0, [sim.OpWords]uint64{sim.FileClose | ino<<8}, int32(EIO))
		}
		if got := r.excused(writer, call(1, [sim.OpWords]uint64{sim.FileWrite | ino<<8, 0, 8}, int32(EIO)), int32(EIO)); got != c.wants {
			t.Errorf("%s: excused %v, want %v", c.name, got, c.wants)
		}
	}
}

// The mixed run excuses a write failing EIO for a lock whose unlock failed only while the daemon says it
// refuses changes, and only once it took a new session after the unlock, until the holder's close
// returns: every other EIO of a write still fails the run.
func TestAWriteIsExcusedForAFailedUnlockOnlyWhileTheDaemonRefusesChanges(t *testing.T) {
	const ino, other = 0x1c2, 0x1c3
	for _, c := range []struct {
		name          string
		unlock        int32
		take          core.Tick
		says          [][2]core.Tick
		closed, wants bool
		kind          uint64
	}{
		{"refusing since the new session", int32(EIO), 45, [][2]core.Tick{{45, 0}}, false, true, sim.FileWrite},
		{"an append", int32(EIO), 45, [][2]core.Tick{{45, 0}}, false, true, sim.FileAppend},
		{"the daemon never says so", int32(EIO), 45, nil, false, false, sim.FileWrite},
		{"the daemon stopped saying so before the write", int32(EIO), 45, [][2]core.Tick{{45, 46}}, false, false, sim.FileWrite},
		{"the unlock done", 0, 45, [][2]core.Tick{{45, 0}}, false, false, sim.FileWrite},
		{"no new session", int32(EIO), 0, [][2]core.Tick{{45, 0}}, false, false, sim.FileWrite},
		{"the session before the unlock failed", int32(EIO), 35, [][2]core.Tick{{35, 0}}, false, false, sim.FileWrite},
		{"closed since", int32(EIO), 45, [][2]core.Tick{{45, 0}}, true, false, sim.FileWrite},
		{"a read", int32(EIO), 45, [][2]core.Tick{{45, 0}}, false, false, sim.FileRead},
	} {
		r := &fsRun{s: sim.New(1, sim.DefaultSettings()), clients: 2, nodeOf: []int{0, 0}, mix: &mixRun{}, reps: [3]*metaRep{{}, {}, {}}}
		r.hist = sim.NewHistory(r.s, 16)
		d := &daemon{r: r}
		r.ds = []*daemon{d}
		call := func(client uint32, in [sim.OpWords]uint64, errno int32) sim.Op {
			r.s.Advance(r.s.Time() + 10)
			i := r.hist.Invoke(client, in)
			r.s.Advance(r.s.Time() + 10)
			r.hist.Complete(i, [sim.OpWords]uint64{uint64(errno)})
			return r.hist.Ops()[i]
		}
		locker := &runProc{d: d, p: &sim.Process{}, client: 0, open: true, ino: ino, op: 1 << 30}
		writer := &runProc{d: d, p: &sim.Process{}, client: 1, open: true, ino: other, op: 1 << 30, openAt: 46}
		d.procs = []*runProc{locker, writer}
		call(0, [sim.OpWords]uint64{sim.FileLock | ino<<8, 1}, 0)
		call(0, [sim.OpWords]uint64{sim.FileLock | ino<<8, 2}, c.unlock)
		if c.take > 0 {
			r.takes[0] = append(r.takes[0], c.take)
		}
		r.refusals[0] = c.says
		if c.closed {
			call(0, [sim.OpWords]uint64{sim.FileClose | ino<<8}, int32(EIO))
		}
		if got := r.excused(writer, call(1, [sim.OpWords]uint64{c.kind | other<<8, 0, 8}, int32(EIO)), int32(EIO)); got != c.wants {
			t.Errorf("%s: excused %v, want %v", c.name, got, c.wants)
		}
	}
}

// A cut whose purge is pending excuses the loss of another process's write past it only until the
// write's own node took it.
func TestACutExcusesNoWriteCalledAfterItsNodesDrain(t *testing.T) {
	r := &fsRun{s: sim.New(1, sim.DefaultSettings())}
	r.hist = sim.NewHistory(r.s, 1)
	r.s.Advance(100)
	w := &ghostWrite{op: r.hist.Invoke(0, [sim.OpWords]uint64{sim.FileWrite}), daemon: 1}
	for _, c := range []struct {
		name  string
		cut   cut
		wants bool
	}{
		{"taken by no node", cut{at: 50}, true},
		{"taken by another node", cut{at: 50, took: [maxClients]core.Tick{0: 60}}, true},
		{"taken by its own node", cut{at: 50, took: [maxClients]core.Tick{1: 60}}, false},
		{"taken by its own node after the call", cut{at: 50, took: [maxClients]core.Tick{1: 110}}, true},
		{"purged", cut{at: 50, purged: 60}, false},
	} {
		if got := r.mayCut(w, 10, []cut{c.cut}); got != c.wants {
			t.Errorf("%s: excused %v, want %v", c.name, got, c.wants)
		}
	}
}

// A drain whose read failed brought its node no cut: a write called after it may still be cut, and one
// called after the next drain, whose read is answered, may not.
func TestADrainWhoseReadFailedTookNoCut(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(8192)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.now += 1000
	b := otherNode(h)
	b.now = h.now
	b.resize(ino, 10)

	r := &fsRun{s: sim.New(1, sim.DefaultSettings())}
	r.hist = sim.NewHistory(r.s, 2)
	r.tg.cuts = map[uint64][]cut{ino: {{at: 50, size: 10, ctime: h.attr(ino).Ctime}}}
	r.s.Advance(100)
	d := &daemon{r: r, k: 1, g: &Mount{m: h.m}, procs: []*runProc{{ino: ino}}}
	mayCut := func() bool {
		d.noteTaken()
		r.s.Advance(r.s.Time() + 10)
		w := &ghostWrite{op: r.hist.Invoke(0, [sim.OpWords]uint64{sim.FileWrite}), daemon: d.k}
		return r.mayCut(w, 10, r.tg.cuts[ino])
	}
	h.held = true
	h.m.Drain(&h.ctx, h.ask(ino), &h.out)
	h.serve()
	d.noteTaken()
	h.m.ReadFailed(&h.ctx, h.reads[0].Token, &h.out)
	h.reads, h.held = nil, false
	h.serve()
	if !mayCut() {
		t.Error("a write called after a drain whose read failed is held to be past the cut")
	}
	h.m.Drain(&h.ctx, h.ask(ino), &h.out)
	h.serve()
	if mayCut() {
		t.Error("a write called after a drain that took the cut is excused as cut by it")
	}
}

// A word of a crashed client's write is stale only past what that client committed, whose Txn may
// land after the crash and end at any WRITE the kernel split the write into, and only to a read
// called after the crash: one that waited on its device meanwhile may have read it before.
func TestACrashedClientsWordIsStaleOnlyPastItsCommitAndToLaterReads(t *testing.T) {
	const ino, off, end, id, crash = 0x46, 24944, 30056, 17, 200
	for _, c := range []struct {
		name  string
		grown uint64
		read  core.Tick
		at    uint64
		wants bool
	}{
		{"nothing committed", 0, 300, off, true},
		{"the whole write committed", end, 300, end - 8, false},
		{"its first WRITE committed", 28672, 300, 28664, false},
		{"past its first WRITE, committed alone", 28672, 300, 28672, true},
		{"its first direct WRITE committed", off + sim.PageSize, 300, off, false},
		{"another client's growth inside it", 28000, 300, off, true},
		{"a read called before the crash", 0, 150, off, false},
	} {
		r := &fsRun{s: sim.New(1, sim.DefaultSettings())}
		r.hist = sim.NewHistory(r.s, 2)
		w := &ghostWrite{ino: ino, off: off, end: end}
		r.tg = truncGhost{writes: map[uint64]*ghostWrite{id: w}, byIno: map[uint64][]*ghostWrite{ino: {w}}}
		r.s.Advance(100)
		w.op = r.hist.Invoke(0, [sim.OpWords]uint64{sim.FileWrite | ino<<8, off, end - off, id})
		pr := &runProc{d: &daemon{r: r}, p: &sim.Process{Data: binary.LittleEndian.AppendUint64(nil, id<<32|c.at/8)}, client: 1, ino: ino}
		read := func() { pr.op = r.hist.Invoke(1, [sim.OpWords]uint64{sim.FileRead | ino<<8, c.at, 8}) }
		if c.read < crash {
			r.s.Advance(c.read)
			read()
		}
		r.s.Advance(crash)
		r.tg.died(0, crash)
		if c.grown != 0 {
			r.covers(ino, c.grown)
		}
		if c.read > crash {
			r.s.Advance(c.read)
			read()
		}
		r.checkRead(pr, c.at)
		if got := r.tg.err != nil; got != c.wants {
			t.Errorf("%s: stale %v, want %v: %v", c.name, got, c.wants, r.tg.err)
		}
	}
}

// A synced write goes out as several WRITEs, and one that lands commits the size over another of the call that failed or
// is still out, whose range then shows what a dead client left there (#409). The truncate run excuses that range alone, and
// only while the later write has not succeeded.
func TestADeadClientsBytesAreExcusedUnderASyncedWriteThatDidNotSucceed(t *testing.T) {
	const ino, off, end = 0xc3, 3592, 10456
	for _, c := range []struct {
		name       string
		done, sync bool
		errno      int32
		at         uint64
		stale      bool
	}{
		{"failed", true, true, int32(EIO), 6304, false},
		{"unanswered", false, true, 0, 6304, false},
		{"succeeded", true, true, 0, 6304, true},
		{"failed, past its range", true, true, int32(EIO), 9400, true},
		{"failed, not synced", true, false, int32(EIO), 6304, true},
	} {
		r := &fsRun{s: sim.New(1, sim.DefaultSettings())}
		r.hist = sim.NewHistory(r.s, 2)
		dead := &ghostWrite{op: r.hist.Invoke(0, [sim.OpWords]uint64{sim.FileWrite | ino<<8, off, end - off}), ino: ino, off: off, end: end, died: 50}
		r.s.Advance(50 + 2*lateLand)
		later := &ghostWrite{op: r.hist.Invoke(1, [sim.OpWords]uint64{sim.FileWrite | ino<<8, 2408, 6984}), daemon: 1, ino: ino, off: 2408, end: 9392, direct: c.sync}
		if c.done {
			r.hist.Complete(later.op, [sim.OpWords]uint64{uint64(c.errno)})
		}
		r.tg.byIno = map[uint64][]*ghostWrite{ino: {dead, later}}
		if got := r.stale(dead, c.at, r.s.Time()+10); got != c.stale {
			t.Errorf("%s: the dead client's bytes at %d fail the run %v, want %v", c.name, c.at, got, c.stale)
		}
	}
}

// A synced write whose first WRITE told of a flush the devices had refused, and whose daemon then crashed, returns that
// ENOSPC, as Linux returns the first error of a call's WRITEs. The adoption run takes it for the report also when the flush was
// refused before the call, while the handle still owed it, and takes no other ENOSPC for one.
func TestASyncedWriteMayReportARefusalFromBeforeItsCallAfterARestart(t *testing.T) {
	const ino = 0x183
	for _, c := range []struct {
		name           string
		refused, owed  core.Tick
		synced, passes bool
	}{
		{"refused before the call and owed", 5, 5, true, true},
		{"refused before the call and told", 5, 0, true, false},
		{"refused in the call, before the restart", 15, 0, true, true},
		{"refused by no device", 0, 0, true, false},
		{"an fsync, the refusal owed before the restart", 5, 5, false, false},
	} {
		r := &fsRun{s: sim.New(1, sim.DefaultSettings()), clients: 1, nodeOf: []int{0}, writeBack: true, reps: [3]*metaRep{{}, {}, {}}}
		r.hist = sim.NewHistory(r.s, 1)
		d := &daemon{r: r}
		r.refusedAt[0] = map[uint64][]core.Tick{}
		if c.refused != 0 {
			r.refusedAt[0][ino] = []core.Tick{c.refused}
		}
		kind, out := uint64(sim.FileFsync), [sim.OpWords]uint64{uint64(ENOSPC)}
		if c.synced {
			kind, out[3] = sim.FileWrite, 1
		}
		r.s.Advance(10)
		op := r.hist.Invoke(0, [sim.OpWords]uint64{kind | ino<<8, 0, 8})
		r.s.Advance(30)
		r.hist.Complete(op, out)
		pr := &runProc{d: d, p: &sim.Process{Errno: int32(ENOSPC)}, open: true, ino: ino, op: op, lost: true, lostAt: 20, owed: c.owed}
		if told := r.lostCall(pr); told != c.passes || (r.adopt.err == nil) != c.passes {
			t.Errorf("%s: taken for the report %v, want %v; the run says %v", c.name, told, c.passes, r.adopt.err)
		}
	}
}
