package fsclient

import (
	"encoding/binary"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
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

// A cut whose purge is pending excuses the loss of another process's write past it only until the
// write's own node drained it.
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
		{"no drain yet", cut{at: 50}, true},
		{"another node's drain", cut{at: 50, took: [maxClients]core.Tick{0: 60}}, true},
		{"its own node's drain", cut{at: 50, took: [maxClients]core.Tick{1: 60}}, false},
		{"its own node's drain after the call", cut{at: 50, took: [maxClients]core.Tick{1: 110}}, true},
		{"purged", cut{at: 50, purged: 60}, false},
	} {
		if got := r.mayCut(w, 10, []cut{c.cut}); got != c.wants {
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
