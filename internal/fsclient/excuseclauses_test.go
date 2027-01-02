package fsclient

import (
	"encoding/binary"
	"errors"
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
	const waits = -1 // The lock call has not returned.
	for _, c := range []struct {
		name          string
		lock          Lock
		adopt, take   core.Tick
		errno         int32
		closed, wants bool
	}{
		{"an adoption, then a session", held, 12, 15, int32(EIO), false, true},
		{"an adoption, then a session, the call still out", held, 12, 15, waits, false, true},
		{"no new session, the call still out", held, 12, 0, waits, false, false},
		{"not granted before the adoption, the call still out", Lock{}, 12, 15, waits, false, false},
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
			if errno != waits {
				r.hist.Complete(i, [sim.OpWords]uint64{uint64(errno)})
			}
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

// A purge may take longer than purgeWait only by the time its drain waited in a mount for a request that held
// the file before it, up to purgeWait more.
func TestAPurgeIsExcusedOnlyWhileItsDrainWaitsItsTurn(t *testing.T) {
	for _, c := range []struct {
		name         string
		behind       bool
		waits, after core.Tick
		wants        bool
	}{
		{"behind a write", true, purgeWait - 10, 20, true},
		{"behind a write, and longer than purgeWait after it", true, 10, purgeWait + 10, false},
		{"behind a write for ever", true, 2 * purgeWait, 20, false},
		{"behind nothing", false, purgeWait - 10, 20, false},
	} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, pattern(8192)))
		r := &fsRun{s: sim.New(1, sim.DefaultSettings())}
		r.hist = sim.NewHistory(r.s, 2)
		r.s.Advance(settleFrom + 10)
		start := r.s.Time()
		r.tg = truncGhost{pending: map[uint64]bool{ino: true}, turns: map[uint64]*[maxClients]turn{}}
		d := &daemon{r: r, k: 1, g: &Mount{m: h.m}}
		h.held = true
		if c.behind {
			h.write(ino, fh, core.ChunkSize, pattern(8192))
		}
		h.m.Drain(&h.ctx, h.ask(ino), &h.out)
		h.serve()
		d.noteTurns()
		r.s.Advance(r.s.Time() + c.waits)
		h.held = false
		for _, tx := range h.sent {
			h.answerTxn(tx)
		}
		h.serve()
		d.noteTurns()
		r.s.Advance(r.s.Time() + c.after)
		r.tg.late(r, ino, cut{at: start, purged: start + c.waits + c.after})
		if got := r.tg.slow == nil; got != c.wants {
			t.Errorf("%s: excused %v, want %v", c.name, got, c.wants)
		}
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

// The Txn of a client that crashed no later than another commits the other's bytes too, as it may land after both crashes.
// One of a client that outlived the other does not.
func TestAnEarlierCrashedClientsLateTxnCommitsALaterOnes(t *testing.T) {
	const ino, size, crash = 0x46, 32768, 200
	for _, c := range []struct {
		other     core.Tick
		committed uint64
	}{{150, size}, {crash, size}, {250, 0}} {
		r := &fsRun{s: sim.New(1, sim.DefaultSettings())}
		r.hist = sim.NewHistory(r.s, 2)
		w, x := &ghostWrite{ino: ino, off: 24944, end: 30056}, &ghostWrite{ino: ino, off: 0, end: size, daemon: 1}
		r.tg = truncGhost{writes: map[uint64]*ghostWrite{1: w, 2: x}, byIno: map[uint64][]*ghostWrite{ino: {w, x}}}
		r.tg.died(1, c.other)
		r.tg.died(0, crash)
		r.covers(ino, size)
		if w.size != c.committed {
			t.Errorf("the other client crashed at %d and this one at %d: committed to %d, want %d", c.other, crash, w.size, c.committed)
		}
	}
}

// A read's EIO is excused by a loss no fsync reported only while there is one: with no loss of its file on its node, with one a
// later fsync failed with, or with one that ended before the read's handle was opened, it fails the run. An fsync that
// failed at the instant of the loss came before it, and reported another.
func TestAReadsEIOIsExcusedOnlyByALossStillToBeReported(t *testing.T) {
	const ino, lostAt, openAt, readAt = 0x937, 100, 120, 200
	for _, c := range []struct {
		name  string
		ino   uint64
		loss  [2]core.Tick
		sync  core.Tick
		errno fuseproto.Errno
		wants bool
	}{
		{"no loss", ino, [2]core.Tick{}, 0, 0, false},
		{"no loss, an fsync failed", ino, [2]core.Tick{}, lostAt, EIO, false},
		{"a loss of another file", ino + 1, [2]core.Tick{lostAt, 0}, 0, 0, false},
		{"a loss", ino, [2]core.Tick{lostAt, 0}, 0, 0, true},
		{"an fsync failed at the instant of the loss", ino, [2]core.Tick{lostAt, 0}, lostAt, EIO, true},
		{"an fsync failed before the loss", ino, [2]core.Tick{lostAt, 0}, lostAt - 1, EIO, true},
		{"an fsync failed just after the loss", ino, [2]core.Tick{lostAt, 0}, lostAt + 1, EIO, false},
		{"an fsync returned 0 after the loss", ino, [2]core.Tick{lostAt, 0}, lostAt + 1, 0, true},
		{"the loss gone before the open", ino, [2]core.Tick{lostAt, openAt - 1}, 0, 0, false},
	} {
		r := &fsRun{s: sim.New(1, sim.DefaultSettings()), clients: 2, nodeOf: []int{0, 0}, reps: [3]*metaRep{{}, {}, {}}, writeBack: true}
		r.hist = sim.NewHistory(r.s, 16)
		d := &daemon{r: r}
		r.ds = []*daemon{d}
		if c.loss[0] != 0 {
			r.adopt.unreported[0] = map[uint64][][2]core.Tick{c.ino: {c.loss}}
		}
		if c.sync != 0 {
			r.s.Advance(c.sync)
			i := r.hist.Invoke(0, [sim.OpWords]uint64{sim.FileFsync | ino<<8})
			r.hist.Complete(i, [sim.OpWords]uint64{uint64(c.errno)})
		}
		reader := &runProc{d: d, p: &sim.Process{}, client: 1, open: true, direct: true, ino: ino, openAt: openAt, openedAt: openAt + 10}
		d.procs = []*runProc{reader}
		r.s.Advance(readAt)
		reader.op = r.hist.Invoke(1, [sim.OpWords]uint64{sim.FileRead | ino<<8, 0, 8})
		r.hist.Complete(reader.op, [sim.OpWords]uint64{uint64(EIO)})
		if got := r.excused(reader, r.hist.Ops()[reader.op], int32(EIO)); got != c.wants {
			t.Errorf("%s: excused %v, want %v", c.name, got, c.wants)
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

// A daemon answers the first WRITE of a synced write through a direct handle, and before the second a program's
// acknowledged bytes are lost: the daemon dies, or a disk refuses their flush. The second fails with the loss, whose error
// the kernel drops: the write returns the first one's bytes. The close after it may return 0; the next call to sync
// must report the loss. A write that returned whole, one through a cached handle, whose call fails with any of
// its WRITEs, and a close with no such write since the loss passed over it.
func TestAShortSyncedWriteLeavesTheLossToTheNextSync(t *testing.T) {
	const ino, asked = 0x103, 4264
	write := [sim.OpWords]uint64{sim.FileWrite | ino<<8, 65368, asked}
	fsync, closes := [sim.OpWords]uint64{sim.FileFsync | ino<<8}, [sim.OpWords]uint64{sim.FileClose | ino<<8}
	for _, c := range []struct {
		name   string
		cached bool
		// wrote is what the write in hand at the loss returned, 0 for none in hand, and before whether a short one returned
		// before the loss.
		wrote  uint64
		before bool
		next   [sim.OpWords]uint64
		errno  int32
		ok     bool
	}{
		{"short, then a close", false, 4096, false, closes, 0, true},
		{"short, then a close that fails", false, 4096, false, closes, int32(EIO), true},
		{"short, then an fsync that fails", false, 4096, false, fsync, int32(EIO), true},
		{"short, then a clean fsync", false, 4096, false, fsync, 0, false},
		{"short, then a clean synced write", false, 4096, false, write, 0, false},
		{"short through a cached handle, then a close", true, 4096, false, closes, 0, false},
		{"no write, then a close", false, 0, false, closes, 0, false},
		{"short before the loss, then a close", false, 0, true, closes, 0, false},
	} {
		for _, dies := range []bool{false, true} {
			r := &fsRun{s: sim.New(1, sim.DefaultSettings()), clients: 1, nodeOf: []int{0}, reps: [3]*metaRep{{}, {}, {}}, writeBack: true}
			r.hist = sim.NewHistory(r.s, 16)
			d := &daemon{r: r}
			r.ds = []*daemon{d}
			pr := &runProc{d: d, p: &sim.Process{}, op: -1, open: true, ino: ino, openAt: 10, direct: !c.cached}
			d.procs = []*runProc{pr}
			loses := func(idle bool) {
				if dies {
					r.lose(pr, pr.op, idle)
				} else {
					pr.owed = r.s.Time()
				}
			}
			call := func(in [sim.OpWords]uint64, wrote uint64, errno int32, during func(idle bool)) {
				r.s.Advance(r.s.Time() + 10)
				pr.op = r.hist.Invoke(0, in)
				r.s.Advance(r.s.Time() + 10)
				during(false)
				r.s.Advance(r.s.Time() + 10)
				synced := uint64(0)
				if in[0]&0xff == sim.FileWrite {
					synced = 1
				}
				pr.p.Errno = errno
				r.hist.Complete(pr.op, [sim.OpWords]uint64{uint64(errno), wrote, 0, synced})
				pr.noteShort()
				if pr.lost {
					r.lostCall(pr)
				}
				r.lossReported(pr)
			}
			nothing := func(bool) {}
			r.s.Advance(20)
			if c.before {
				call(write, 4096, 0, nothing)
			}
			if c.wrote != 0 {
				call(write, c.wrote, 0, loses)
			} else {
				r.s.Advance(r.s.Time() + 10)
				loses(true)
			}
			call(c.next, c.next[2], c.errno, nothing)
			if err := errors.Join(r.adopt.err, r.lossErr); (err == nil) != c.ok {
				t.Errorf("%s, the daemon dies %t: %v, want it to pass: %t", c.name, dies, err, c.ok)
			}
		}
	}
}

// A synced write through a direct handle that began after the successor adopted the loss meets it at its first WRITE, whose
// error the program always gets: one that returned short passed over it.
func TestAShortSyncedWriteBegunAfterTheLossPassedOverIt(t *testing.T) {
	r := &fsRun{s: sim.New(1, sim.DefaultSettings()), clients: 1, nodeOf: []int{0}, reps: [3]*metaRep{{}, {}, {}}, writeBack: true}
	r.hist = sim.NewHistory(r.s, 16)
	d := &daemon{r: r}
	r.ds = []*daemon{d}
	pr := &runProc{d: d, p: &sim.Process{}, open: true, ino: 0x103, openAt: 10, direct: true}
	d.procs = []*runProc{pr}
	r.s.Advance(20)
	r.lose(pr, -1, true)
	r.s.Advance(30)
	pr.op = r.hist.Invoke(0, [sim.OpWords]uint64{sim.FileWrite | 0x103<<8, 65368, 4264})
	r.hist.Complete(pr.op, [sim.OpWords]uint64{0, 4096, 0, 1})
	r.lostCall(pr)
	if r.adopt.err == nil {
		t.Error("a short write begun after the loss passes")
	}
}

// A synced write through a direct handle that returned short dropped the error of its last WRITE. If the file lost writes
// while it ran, that error may have told of the loss, which the handle's next sync then fails with too, no fault running
// beside it (issue #575). Any other EIO of that sync still fails the run.
func TestTheSyncAfterAWriteThatHidALossIsExcused(t *testing.T) {
	const ino, other = 0x145, 0x146
	for _, c := range []struct {
		name          string
		file          uint64
		lost          core.Tick
		wrote         uint64
		cached, since bool
		node          int
		by            uint64
		errno         int32
		wants         bool
	}{
		{"lost while the write ran", ino, 25, 4096, false, false, 0, sim.FileFsync, int32(EIO), true},
		{"lost for space", ino, 25, 4096, false, false, 0, sim.FileFsync, int32(ENOSPC), true},
		{"a crash's loss told as one for space", ino, 25, 4096, false, false, 0, sim.FileFsync, int32(ENOSPC), false},
		{"nothing lost", 0, 0, 4096, false, false, 0, sim.FileFsync, int32(EIO), false},
		{"another file's loss", other, 25, 4096, false, false, 0, sim.FileFsync, int32(EIO), false},
		{"lost before the write, whose first WRITE meets it", ino, 15, 4096, false, false, 0, sim.FileFsync, int32(EIO), false},
		{"lost after the write", ino, 35, 4096, false, false, 0, sim.FileFsync, int32(EIO), false},
		{"the write whole", ino, 25, 8192, false, false, 0, sim.FileFsync, int32(EIO), false},
		{"a cached handle", ino, 25, 4096, true, false, 0, sim.FileFsync, int32(EIO), false},
		{"a sync succeeded since", ino, 25, 4096, false, true, 0, sim.FileFsync, int32(EIO), false},
		{"a write that syncs succeeded since", ino, 25, 4096, false, true, 0, sim.FileWrite, int32(EIO), false},
		{"another node's loss", ino, 25, 4096, false, false, 1, sim.FileFsync, int32(EIO), false},
	} {
		for _, next := range []uint64{sim.FileWrite, sim.FileFsync} {
			r := &fsRun{s: sim.New(1, sim.DefaultSettings()), clients: 1, nodeOf: []int{0}, reps: [3]*metaRep{{}, {}, {}}, writeBack: true}
			r.hist = sim.NewHistory(r.s, 16)
			r.ds = []*daemon{{r: r}}
			pr := &runProc{d: r.ds[0], p: &sim.Process{}, open: true, ino: ino, openAt: 5, openedAt: 10, direct: !c.cached}
			if c.lost != 0 {
				r.adopt.lossAt[c.node] = map[uint64][]core.Tick{c.file: {c.lost}}
				if c.errno == int32(ENOSPC) && c.wants {
					r.refusedAt[0] = map[uint64][]core.Tick{c.file: {c.lost}}
				}
			}
			call := func(kind, wrote uint64, errno int32) sim.Op {
				pr.op = r.hist.Invoke(0, [sim.OpWords]uint64{kind | ino<<8, 0, 8192})
				r.s.Advance(r.s.Time() + 10)
				r.hist.Complete(pr.op, [sim.OpWords]uint64{uint64(errno), wrote, 0, 1})
				return r.hist.Ops()[pr.op]
			}
			r.s.Advance(20)
			call(sim.FileWrite, c.wrote, 0)
			r.s.Advance(40)
			if c.since {
				call(c.by, 8192, 0)
			}
			if got := r.excused(pr, call(next, 0, c.errno), c.errno); got != c.wants {
				t.Errorf("%s, then call kind %d: excused %v, want %v", c.name, next, got, c.wants)
			}
		}
	}
}

// A full disk refuses a flush, and the daemon dies before every handle of the file has reported the loss. Its successor
// kept the buffers, so the crash itself loses nothing, but the state says only that a handle has a loss to report: its
// next read, as its next sync, fails EIO where the predecessor would have said ENOSPC. EIO with no refusal, no
// successor, or neither since the handle's open is still a failure.
func TestARefusalASuccessorTellsAsEIOIsExcused(t *testing.T) {
	const ino, other = 0x1c3, 0x1c4
	for _, c := range []struct {
		name             string
		file             uint64
		refused, resumed core.Tick
		wants            bool
	}{
		{"refused, then taken over", ino, 20, 30, true},
		{"taken over alone", ino, 0, 30, false},
		{"refused alone", ino, 20, 0, false},
		{"another file's refusal", other, 20, 30, false},
		{"refused before the open", ino, 5, 30, false},
	} {
		for _, kind := range []uint64{sim.FileRead, sim.FileMapRead, sim.FileCopy, sim.FileFsync, sim.FileClose, sim.FileWrite} {
			r := &fsRun{s: sim.New(1, sim.DefaultSettings()), clients: 1, nodeOf: []int{0}, reps: [3]*metaRep{{}, {}, {}}, writeBack: true, kept: true}
			r.hist = sim.NewHistory(r.s, 1)
			r.ds = []*daemon{{r: r}}
			pr := &runProc{d: r.ds[0], p: &sim.Process{}, open: true, ino: ino, openAt: 10, openedAt: 10, direct: true}
			if c.refused != 0 {
				r.refusedAt[0] = map[uint64][]core.Tick{c.file: {c.refused}}
			}
			if c.resumed != 0 {
				r.adopt.resumed[0] = []core.Tick{c.resumed}
			}
			r.s.Advance(40)
			pr.op = r.hist.Invoke(0, [sim.OpWords]uint64{kind | ino<<8, 0, 8})
			r.s.Advance(50)
			r.hist.Complete(pr.op, [sim.OpWords]uint64{uint64(EIO), 0, 0, 1})
			if got := r.excused(pr, r.hist.Ops()[pr.op], int32(EIO)); got != c.wants {
				t.Errorf("%s, then call kind %d: excused %v, want %v", c.name, kind, got, c.wants)
			}
		}
	}
}

// A write that syncs goes out as several WRITEs. The daemon answers the first ENOSPC, for a write before the
// call whose flush was refused, and crashes; its successor fails the others EIO, and the call returns the
// first error. That tells the process of its losses. ENOSPC with no refusal it has yet to hear of does not,
// nor does one from an fsync, which is one request: answered before the crash, it returned before it.
func TestAWriteThatSyncsAcrossAnAdoptionMayReportARefusalFromBeforeTheCall(t *testing.T) {
	const ino = 0x1c2
	write, fsync := [sim.OpWords]uint64{sim.FileWrite | ino<<8, 0, 8}, [sim.OpWords]uint64{sim.FileFsync | ino<<8}
	for _, c := range []struct {
		name              string
		in                [sim.OpWords]uint64
		refused, reported core.Tick
		told              bool
	}{
		{"refused before the call", write, 20, 0, true},
		{"refused in the call", write, 45, 0, true},
		{"none refused", write, 0, 0, false},
		{"refused before the open", write, 5, 0, false},
		{"refused before the last report", write, 20, 25, false},
		{"an fsync", fsync, 20, 0, false},
	} {
		r := &fsRun{s: sim.New(1, sim.DefaultSettings()), clients: 1, nodeOf: []int{0}, reps: [3]*metaRep{{}, {}, {}}, writeBack: true}
		r.hist = sim.NewHistory(r.s, 16)
		d := &daemon{r: r}
		r.ds = []*daemon{d}
		if c.refused != 0 {
			r.refusedAt[0] = map[uint64][]core.Tick{ino: {c.refused}}
		}
		pr := &runProc{d: d, p: &sim.Process{}, open: true, ino: ino, openAt: 10, reported: c.reported}
		d.procs = []*runProc{pr}
		r.s.Advance(40)
		pr.op = r.hist.Invoke(0, c.in)
		r.s.Advance(50)
		r.lose(pr, pr.op, false)
		r.s.Advance(60)
		pr.p.Errno = int32(ENOSPC)
		r.hist.Complete(pr.op, [sim.OpWords]uint64{uint64(ENOSPC), 0, 0, 1})
		if told := r.lostCall(pr); told != c.told || (r.adopt.err == nil) != c.told {
			t.Errorf("%s: the call counts as a report of the loss: %v, want %v (%v)", c.name, told, c.told, r.adopt.err)
		}
	}
}

// A successor lists lost a handle whose open has yet to return, and a flush it sends is refused before that: the handle
// holds its latest loss, so its close may return ENOSPC. A refusal from before the successor excuses none (#735).
func TestARefusalBeforeTheOpenReturnsMayReplaceTheLossItsHandleHas(t *testing.T) {
	const ino, listed = 5, 10
	for _, refused := range []core.Tick{5, 20} {
		r := &fsRun{s: sim.New(1, sim.DefaultSettings()), clients: 1, nodeOf: []int{0}, reps: [3]*metaRep{{}, {}, {}}, writeBack: true}
		r.hist = sim.NewHistory(r.s, 16)
		d := &daemon{r: r}
		r.ds = []*daemon{d}
		r.refusedAt[0] = map[uint64][]core.Tick{ino: {refused}}
		pr := &runProc{d: d, p: &sim.Process{}, open: true, ino: ino, openAt: 1}
		d.procs = []*runProc{pr}
		r.adopt.unclaimed[0] = map[uint64]core.Tick{pr.p.Fh(): listed}
		pr.op = r.hist.Invoke(0, [sim.OpWords]uint64{sim.FileOpen})
		r.s.Advance(30)
		r.hist.Complete(pr.op, [sim.OpWords]uint64{0, ino})
		r.opened(pr)
		r.s.Advance(40)
		pr.op = r.hist.Invoke(0, [sim.OpWords]uint64{sim.FileClose | ino<<8})
		pr.p.Errno = int32(ENOSPC)
		r.hist.Complete(pr.op, [sim.OpWords]uint64{uint64(ENOSPC)})
		if told, want := r.lostCall(pr), refused > listed; told != want || (r.adopt.err == nil) != want {
			t.Errorf("refused at %d: the close counts as a report of the loss: %v, want %v (%v)", refused, told, want, r.adopt.err)
		}
	}
}

// A crash loses writes of a file, and the call that syncs it next fails with that. Before its process takes the call's
// result, a second crash loses writes again: the first loss is told, or, had the call returned 0, was hidden, and the second is
// owed to the next sync (issue #599).
func TestACallThatReturnedBeforeASecondLossIsJudgedByTheFirst(t *testing.T) {
	const ino = 0xc2
	for _, kind := range []uint64{sim.FileWrite, sim.FileFsync} {
		for _, c := range []struct {
			name            string
			first           bool
			errno, next     int32
			told, again, ok bool
		}{
			{"both told", true, int32(EIO), int32(EIO), true, true, true},
			{"the first hidden", true, 0, int32(EIO), false, true, false},
			{"the second hidden", true, int32(EIO), 0, true, false, false},
			{"no first loss", false, int32(EIO), int32(EIO), false, true, true},
		} {
			r := &fsRun{s: sim.New(1, sim.DefaultSettings()), clients: 1, nodeOf: []int{0}, reps: [3]*metaRep{{}, {}, {}}, writeBack: true}
			r.hist = sim.NewHistory(r.s, 16)
			d := &daemon{r: r}
			r.ds = []*daemon{d}
			pr := &runProc{d: d, p: &sim.Process{}, op: -1, open: true, ino: ino, openAt: 10}
			d.procs = []*runProc{pr}
			call := func(errno int32) {
				r.s.Advance(r.s.Time() + 10)
				pr.op = r.hist.Invoke(0, [sim.OpWords]uint64{kind | ino<<8, 0, 8})
				r.s.Advance(r.s.Time() + 10)
				pr.p.Errno = errno
				r.hist.Complete(pr.op, [sim.OpWords]uint64{uint64(errno), 0, 0, 1})
				r.s.Advance(r.s.Time() + 10)
			}
			r.s.Advance(20)
			if c.first {
				r.lose(pr, pr.op, true)
			}
			call(c.errno)
			r.lose(pr, pr.op, true)
			if told := pr.lost && r.lostCall(pr); told != c.told {
				t.Errorf("call kind %d, %s: the call before the second loss counts as a report of the first: %v, want %v", kind, c.name, told, c.told)
			}
			call(c.next)
			if again := pr.lost && r.lostCall(pr); again != c.again || (r.adopt.err == nil) != c.ok {
				t.Errorf("call kind %d, %s: the call after the second loss counts as its report: %v, want %v; %v, want none: %v", kind, c.name, again, c.again, r.adopt.err, c.ok)
			}
		}
	}
}

// A device refuses a second flush at the tick the call that reported the first returned, and the next fsync, called
// at that tick too, reports it: nothing is owed then. A failed call reports no refusal of after its return, whether the
// process takes it for the first time or again.
func TestReviewAnFsyncCalledAsTheLastReturnedReportsItsLoss(t *testing.T) {
	const ino = 0x1c2
	for _, kind := range []uint64{sim.FileFsync, sim.FileWrite} {
		r := &fsRun{s: sim.New(1, sim.DefaultSettings()), clients: 1, nodeOf: []int{0}, reps: [3]*metaRep{{}, {}, {}}, writeBack: true}
		r.hist = sim.NewHistory(r.s, 1)
		d := &daemon{r: r}
		r.ds = []*daemon{d}
		pr := &runProc{d: d, p: &sim.Process{}, open: true, ino: ino}
		call := func(kind uint64, at core.Tick, errno int32) {
			pr.op = r.hist.Invoke(0, [sim.OpWords]uint64{kind | ino<<8})
			r.s.Advance(at)
			pr.p.Errno = errno
			r.hist.Complete(pr.op, [sim.OpWords]uint64{uint64(errno), 0, 0, 1})
		}
		r.s.Advance(10)
		pr.owed = 5
		call(kind, 20, int32(ENOSPC))
		r.lossReported(pr)
		pr.owed = 20
		if r.lossReported(pr); pr.owed != 20 {
			t.Errorf("call kind %d taken again reported a later loss", kind)
		}
		call(sim.FileFsync, 30, int32(ENOSPC))
		r.lossReported(pr)
		call(sim.FileFsync, 40, 0)
		if r.lossReported(pr); r.lossErr != nil {
			t.Errorf("after call kind %d, a loss an fsync reported is owed still: %v", kind, r.lossErr)
		}
		call(kind, 50, int32(ENOSPC))
		pr.owed = 60
		r.s.Advance(70)
		if r.lossReported(pr); pr.owed != 60 {
			t.Errorf("call kind %d reported a loss of after its return", kind)
		}
	}
}
