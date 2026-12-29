package fsclient

import (
	"bytes"
	"cmp"
	"errors"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// The errnos of locks.
const (
	EINTR   fuseproto.Errno = 4
	EAGAIN  fuseproto.Errno = 11
	EDEADLK fuseproto.Errno = 35
)

// lockScan is the most lock keys of a file a lock request reads: one per session holding it.
const lockScan = 4096

// LockPollMax is the longest a SETLKW held out by another session waits to read the keys again:
// it waits PurgePoll first, twice as long each time after, and PurgePoll again once the session
// table changes.
const LockPollMax = core.Tick(200_000)

// lockRange is bytes [start, end] an owner holds in mode, meta.LockShared or meta.LockExclusive.
type lockRange struct {
	start, end uint64
	mode       byte
}

// lockOwner is one lock owner's ranges of a file: a process's fcntl locks, an open file's OFD
// locks, or an open file's flock; fh the open file it last locked through.
type lockOwner struct {
	id     uint64
	fh     uint64
	pid    uint32
	ranges []lockRange
}

// fileLocks is what the mount's lock owners hold of one file in one kind, meta.LockFlock or 0 for
// fcntl locks, which never conflict with the other kind's. key is the mode of the session's
// lock key, the strongest any owner holds, and foreign set while its value names another daemon, or once a change of it was sent
// that has not succeeded, as it may have landed all the same: a request reads or rewrites such a key before relying on it; busy the request whose scan or Txn changes the key,
// which every other lock request of the file waits behind, as do waiting, the SETLKWs an owner of
// this mount holds out and the requests behind an unlock of their owner's waiting there: a close's
// release runs on after its FLUSH is answered. adopted marks a file whose key a predecessor held,
// as its state lists or the key's value tells: its unlock or downgrade to shared scans the keys, to
// raise the lock floor (FS.Unlock, FS.Lock) to incAt, once the node holds a table that lists the
// mount's incarnation; the node's acknowledged version may lag the one that committed it, even
// settled. refused is meta's error to the last settle's Txn, nil once one starts or its scan failed.
type fileLocks struct {
	ino     uint64
	kind    byte
	owners  []lockOwner
	key     byte
	foreign bool
	adopted bool
	refused error
	busy    *op
	waiting []*op
	// releasing is the request whose release of the key a trace has started.
	releasing *op
	// turn counts the changes of owners, for the writes an owner let go of since a commit (carry).
	turn uint64
}

func lockMode(typ uint32) byte {
	switch typ {
	case fuseproto.LockRead:
		return meta.LockShared
	case fuseproto.LockWrite:
		return meta.LockExclusive
	}
	return 0
}

// lockKind is r's kind of lock: meta.LockFlock for a flock, 0 for an fcntl lock.
func lockKind(r *fuseproto.Request) byte {
	if r.OpFlags&fuseproto.LockFlock != 0 {
		return meta.LockFlock
	}
	return 0
}

func lockType(mode byte) uint32 {
	if mode == meta.LockExclusive {
		return fuseproto.LockWrite
	}
	return fuseproto.LockRead
}

func (w *lockOwner) mode() byte {
	var m byte
	for _, r := range w.ranges {
		m = max(m, r.mode)
	}
	return m
}

// set gives the owner's bytes [start, end] mode, 0 to unlock them.
func (w *lockOwner) set(start, end uint64, mode byte) {
	var rs []lockRange
	for _, r := range w.ranges {
		if r.end < start || r.start > end {
			rs = append(rs, r)
			continue
		}
		if r.start < start {
			rs = append(rs, lockRange{r.start, start - 1, r.mode})
		}
		if r.end > end {
			rs = append(rs, lockRange{end + 1, r.end, r.mode})
		}
	}
	if mode != 0 {
		rs = append(rs, lockRange{start, end, mode})
	}
	w.ranges = rs
}

func (fl *fileLocks) owner(id uint64) int {
	return slices.IndexFunc(fl.owners, func(w lockOwner) bool { return w.id == id })
}

func conflicts(held, want byte) bool {
	return held != 0 && want != 0 && (held == meta.LockExclusive || want == meta.LockExclusive)
}

// conflict reports whether an owner other than id holds a range over bytes [start, end] that
// conflicts with mode. Only the session's key is widened to the whole file; owners of one mount
// conflict by their ranges, as on a local file system. An owner whose close the mount is releasing
// holds none: Linux lets go before close returns, though the release may wait on the file.
func (fl *fileLocks) conflict(id, start, end uint64, mode byte) bool {
	for _, w := range fl.owners {
		if w.id != id && w.overlaps(start, end, mode) && !fl.closing(w.id) {
			return true
		}
	}
	return false
}

// closing reports whether the mount's own release of owner's locks, for a close, holds fl or
// waits on it.
func (fl *fileLocks) closing(owner uint64) bool {
	return fl.busy != nil && releasing(fl.busy, fl, owner) || slices.ContainsFunc(fl.waiting, func(p *op) bool { return releasing(p, fl, owner) })
}

// overlaps reports whether one of the owner's ranges over bytes [start, end] conflicts with mode.
func (w *lockOwner) overlaps(start, end uint64, mode byte) bool {
	return slices.ContainsFunc(w.ranges, func(r lockRange) bool { return r.start <= end && r.end >= start && conflicts(r.mode, mode) })
}

// deadlock reports whether owner id waiting for bytes [start, end] of fl in mode closes a cycle:
// an owner it would wait for waits in a SETLKW on any file of fl's kind, directly or through
// others, for a range id holds. Linux answers a cycle of fcntl locks EDEADLK, across files too.
func (m *Machine) deadlock(fl *fileLocks, id, start, end uint64, mode byte) bool {
	type want struct {
		fl             *fileLocks
		id, start, end uint64
		mode           byte
	}
	todo, seen := []want{{fl, id, start, end, mode}}, []uint64{id}
	for len(todo) > 0 {
		w := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		for _, o := range w.fl.owners {
			if o = w.fl.settled(o); o.id == w.id || !o.overlaps(w.start, w.end, w.mode) {
				continue
			}
			if o.id == id {
				return true
			}
			if slices.Contains(seen, o.id) {
				continue
			}
			seen = append(seen, o.id)
			for _, f := range m.locks {
				if f.kind != fl.kind {
					continue
				}
				for _, p := range f.waiting {
					if p.req.Opcode == fuseproto.OpSetlkw && p.req.LockOwner == o.id {
						todo = append(todo, want{f, o.id, p.req.Lock.Start, p.req.Lock.End, lockMode(p.req.Lock.Type)})
					}
				}
			}
		}
	}
	return false
}

// settled is owner o once its unlocks in flight on fl apply: a close's FLUSH is answered before
// its unlock's Txn, and Linux frees the lock before close returns.
func (fl *fileLocks) settled(o lockOwner) lockOwner {
	for i := -1; i < len(fl.waiting); i++ {
		p := fl.busy
		if i >= 0 {
			p = fl.waiting[i]
		}
		if p != nil && unlocking(p, fl, o.id) {
			o.set(p.req.Lock.Start, p.req.Lock.End, 0)
		}
	}
	return o
}

// after is owner id's ranges once r's lock applies, and need the key's mode then.
func (fl *fileLocks) after(id uint64, r *fuseproto.Request) (w lockOwner, need byte) {
	w = lockOwner{id: id, fh: r.Fh, pid: r.Lock.PID}
	if i := fl.owner(id); i >= 0 {
		w.ranges = slices.Clone(fl.owners[i].ranges)
	}
	w.set(r.Lock.Start, r.Lock.End, lockMode(r.Lock.Type))
	need = w.mode()
	for _, o := range fl.owners {
		if o.id != id {
			need = max(need, o.mode())
		}
	}
	return w, need
}

// weakens reports whether r unlocks, or asks for a mode no stronger than its owner holds over
// every byte it names.
func (fl *fileLocks) weakens(r *fuseproto.Request) bool {
	mode := lockMode(r.Lock.Type)
	if mode == 0 {
		return true
	}
	i := fl.owner(r.LockOwner)
	if i < 0 {
		return false
	}
	held := slices.Clone(fl.owners[i].ranges)
	slices.SortFunc(held, func(a, b lockRange) int { return cmp.Compare(a.start, b.start) })
	next := r.Lock.Start
	for _, h := range held {
		if h.end < next {
			continue
		}
		if h.start > next || h.mode < mode {
			return false
		}
		if h.end >= r.Lock.End {
			return true
		}
		next = h.end + 1
	}
	return false
}

// uninterruptible reports whether r runs to its end though interrupted: it weakens, or lowers the
// mode the owners need of the session's key. A resend's first copy may have lowered the key already,
// and another session taken what it left, so no answer but success keeps r's owner as meta has it;
// and a request lowering the key holds out on no owner of the mount. Another session's key
// refusing it, once a fence freed the session's, still answers EINTR (setlk's step 1). An acquire
// of an owner whose close the mount is releasing holds out on nothing the owner keeps: the close let
// go of it.
func (fl *fileLocks) uninterruptible(r *fuseproto.Request) bool {
	if fl.closing(r.LockOwner) && lockMode(r.Lock.Type) != 0 {
		return false
	}
	var need byte
	for _, o := range fl.owners {
		need = max(need, o.mode())
	}
	_, after := fl.after(r.LockOwner, r)
	return after < need || fl.weakens(r)
}

// SetSessions takes the newest session table the node holds, which says whose lock keys are free;
// its acknowledged version is the floor of every chunk write the mount sends from then on.
func (g *Mount) SetSessions(t *chunkstore.SessionTable) {
	g.tab = t
	g.raiseFloor(t.Acked)
	if g.m != nil {
		g.m.SetSessions(t)
	}
}

// wakeIncListed runs the machine's unlocks of predecessors' locks that wait for a session table
// listing the mount's incarnation, once the node holds one.
func (g *Mount) wakeIncListed(ctx *core.Context) {
	if g.m != nil && g.m.incWait && g.m.incAt != 0 {
		g.feed(ctx, g.m.incListed)
	}
}

// LockFloor is the newest lock floor the mount's lock requests read, or its predecessor's: the
// floor a successor adopting the mount names until its own lock requests read it.
func (g *Mount) LockFloor() uint64 {
	if g.m == nil {
		return g.resumedFloor
	}
	return g.m.floor
}

// raiseFloor raises the floor of the mount's chunk writes and reads to v.
func (g *Mount) raiseFloor(v uint64) {
	g.floor = max(g.floor, v)
	if g.cl != nil {
		g.cl.SetFloor(g.floor)
	}
}

// SetSessions takes the newest session table the node holds, which says whose lock keys are free.
func (m *Machine) SetSessions(t *chunkstore.SessionTable) {
	s := &m.sessions
	if m.sessKnown && (t.Version < s.Version || t.Version == s.Version && t.Next <= s.Next && t.Acked <= s.Acked) {
		return
	}
	s.Version, s.Acked, s.Next, s.Live, m.sessKnown = t.Version, t.Acked, t.Next, append(s.Live[:0], t.Live...), true
	if m.incAt == 0 && m.inc != 0 && t.Older(m.cfg.Session, m.inc-1) {
		m.incAt = t.Version
	}
	for _, o := range m.ops {
		o.lpoll = 0
	}
}

// holding reports whether session id may still hold its lock keys: unless the table shows it gone
// with every fence acknowledged, as Control.Holding has it; a fence not yet acknowledged leaves
// the key held, as does an ID the table has not handed out.
func (m *Machine) holding(id uint64) bool {
	s := &m.sessions
	if !m.sessKnown || id >= s.Next || id == m.cfg.Session {
		return true
	}
	_, live := slices.BinarySearch(s.Live, id)
	return live || s.Acked < s.Version && !m.plant.lockUnacked
}

func (m *Machine) fileLocks(ino uint64, kind byte, add bool) *fileLocks {
	if i := slices.IndexFunc(m.locks, func(fl *fileLocks) bool { return fl.ino == ino && fl.kind == kind }); i >= 0 {
		return m.locks[i]
	}
	if !add {
		return nil
	}
	// ponytail: a linear search of the files locked; index them if a mount locks many at once.
	fl := &fileLocks{ino: ino, kind: kind, turn: 1}
	m.locks = append(m.locks, fl)
	return fl
}

// lockHeld reports a lock of ino, of either kind, granted to a process of the node.
func (m *Machine) lockHeld(ino uint64) bool {
	return slices.ContainsFunc(m.locks, func(fl *fileLocks) bool { return fl.ino == ino && len(fl.owners) > 0 })
}

// scanLocks reads the file's lock keys of o's kind into o.scan, after PurgePoll or o.lpoll when
// poll.
func (m *Machine) scanLocks(o *op, poll bool, out *Output) {
	kind := lockKind(&o.req)
	start := len(o.vbuf)
	o.vbuf = append(m.bound(o.vbuf, o.req.NodeID, meta.InodeLock), kind|meta.LockShared)
	mid := len(o.vbuf)
	o.vbuf = append(m.bound(o.vbuf, o.req.NodeID, meta.InodeLock), (kind|meta.LockFloorMode)+1)
	out.Reads = append(out.Reads, Read{Token: m.token(o, -1, waitRead), Start: o.vbuf[start:mid:mid], End: o.vbuf[mid:len(o.vbuf):len(o.vbuf)], Limit: lockScan, Poll: poll, After: max(o.lpoll, PurgePoll)})
}

// holders are the lock keys o's scan found, each with whether its session may still hold it.
func (m *Machine) holders(o *op) []meta.Holder {
	var hs []meta.Holder
	for _, kv := range o.scan {
		var k meta.Key
		if meta.DecodeKey(kv.Key, &k) == nil && k.Tag == meta.InodeLock {
			hs = append(hs, meta.Holder{Mode: k.Mode, Session: k.Session, Live: m.holding(k.Session), Value: kv.Value})
		}
	}
	return hs
}

// setlk takes a SETLK or SETLKW, or a close's release of an owner's locks (Unique 0). An owner of
// this mount holding a conflicting lock answers EAGAIN, or holds a SETLKW in memory until it lets
// go. Otherwise, when the strongest mode the mount's owners would hold differs from its key's,
// the session's key changes first through FS.Lock or FS.Unlock: another session's live key
// answers EAGAIN after a random wait of PurgePoll to twice that, so that two nodes' processes
// retrying on one schedule fall out of step, or holds a SETLKW, which reads the keys again,
// waiting longer each time up to LockPollMax, until its holder releases or is fenced. Taking the key drops the kernel's attributes of the file, which
// another node may have written while the session held no key, so a read fetches them and drops
// the pages they show changed; weakening it first commits the
// file's writes, as NFS flushes data under a lock at its release, so the next holder reads them.
func (m *Machine) setlk(o *op, out *Output) {
	fl := m.fileLocks(o.req.NodeID, lockKind(&o.req), true)
	switch o.step {
	case 0:
		if o.intr && !fl.uninterruptible(&o.req) {
			m.fail(o, EINTR, out)
			return
		}
		if m.fenced(&o.req) {
			m.fail(o, EIO, out)
			return
		}
		if fl.busy != o && (fl.busy != nil || slices.ContainsFunc(fl.waiting, func(p *op) bool { return p != o && unlocking(p, fl, o.req.LockOwner) })) {
			fl.waiting = append(fl.waiting, o)
			return
		}
		lk := &o.req.Lock
		if mode := lockMode(lk.Type); mode != 0 && fl.conflict(o.req.LockOwner, lk.Start, lk.End, mode) && !m.plant.lockLocal {
			if o.req.Opcode != fuseproto.OpSetlkw {
				m.fail(o, EAGAIN, out)
				return
			}
			if m.deadlock(fl, o.req.LockOwner, lk.Start, lk.End, mode) {
				m.fail(o, EDEADLK, out)
				return
			}
			if fl.busy == o {
				fl.busy = nil
				m.wake(fl, out)
			}
			fl.waiting = append(fl.waiting, o)
			return
		}
		_, o.lmode = fl.after(o.req.LockOwner, &o.req)
		if m.carry(o, fl, out) {
			return
		}
		settle := o.req.Unique == 0 && o.req.LockOwner == 0
		if o.lmode == fl.key && !settle && !fl.foreign {
			m.covered(o, fl)
			m.granted(o, fl, out)
			return
		}
		if m.beforeListing(o, fl) {
			m.waitListing(o, fl, out)
			return
		}
		fl.busy, o.lsess, o.fs.Req, m.changed = o, m.cfg.Session, nil, true
		if settle {
			fl.refused = nil
		}
		if o.lmode == 0 && fl.key != 0 && !settle && !o.again && !fl.adopted {
			_ = o.fs.Unlock(o.req.NodeID, fl.kind|fl.key, o.lsess, m.writer(), nil, 0)
			o.step, fl.foreign = 2, true
			m.sent(o, trace.FileFree, fl.ino, 0, 0)
			m.sendTxn(o, out)
			return
		}
		o.step = 1
		m.scanLocks(o, false, out)
	case 1:
		if o.lsess != m.cfg.Session {
			m.fail(o, EIO, out)
			return
		}
		hs := m.holders(o)
		if f := meta.LockFloor(hs, fl.kind); f > m.floor && !m.plant.lockFloorLost {
			m.floor, m.changed = f, true
		}
		own := slices.IndexFunc(hs, func(h meta.Holder) bool { return h.Session == o.lsess })
		var val []byte
		was := fl.key
		fl.key = 0
		if own >= 0 {
			fl.key, val = hs[own].Mode&^meta.LockFlock, hs[own].Value
		}
		if was == 0 && fl.key != 0 {
			// The session holds a key the mount did not know of: a Lock Txn whose answer was
			// lost, its resend failing on the key the first copy put, or a predecessor's.
			m.note(o, trace.FileSettled, fl.ino, uint64(fl.kind|fl.key))
			m.keyTaken(o, true, out)
		}
		fl.foreign = fl.key != 0 && !bytes.Equal(val, m.writer())
		fl.adopted = fl.adopted || fl.foreign && !m.plant.foundKeyOwned
		if m.carry(o, fl, out) {
			return
		}
		if m.beforeListing(o, fl) {
			m.waitListing(o, fl, out)
			return
		}
		var err error
		switch {
		case o.lmode == fl.key && (fl.key == 0 || bytes.Equal(val, m.writer())):
			if fl.key == 0 || was != 0 {
				m.covered(o, fl)
			}
			m.granted(o, fl, out)
			return
		case o.lmode == 0 && fl.adopted && m.plant.releaseFloorEarly:
			err = o.fs.Unlock(o.req.NodeID, fl.kind|fl.key, o.lsess, val, hs, m.sessions.Acked)
		case o.lmode == 0 && fl.adopted && !m.plant.releaseFloorLost:
			err = o.fs.Unlock(o.req.NodeID, fl.kind|fl.key, o.lsess, val, hs, m.incAt)
		case o.lmode == 0:
			err = o.fs.Unlock(o.req.NodeID, fl.kind|fl.key, o.lsess, val, nil, 0)
		case fl.adopted && !m.plant.downgradeFloorLost:
			err = o.fs.Lock(o.req.NodeID, fl.kind|o.lmode, o.lsess, hs, m.writer(), m.sessions.Acked, m.incAt)
		default:
			err = o.fs.Lock(o.req.NodeID, fl.kind|o.lmode, o.lsess, hs, m.writer(), m.sessions.Acked, 0)
		}
		if errors.Is(err, meta.ErrLocked) && o.lmode != 0 && !fl.weakens(&o.req) {
			m.locksRefused++
			m.weaken(o, fl, out)
		}
		switch {
		case errors.Is(err, meta.ErrLocked) && fl.weakens(&o.req) && lockMode(o.req.Lock.Type) != meta.LockExclusive:
			// Another session took the key the owners' other locks need: this one's was freed
			// by its fence, which loses those locks, but an unlock always lets go and a
			// downgrade always weakens.
			m.granted(o, fl, out)
		case errors.Is(err, meta.ErrLocked) && o.intr:
			m.fail(o, EINTR, out)
		case errors.Is(err, meta.ErrLocked) && o.req.Opcode != fuseproto.OpSetlkw:
			if m.lockRng == nil {
				m.lockRng = core.NewRand(m.cfg.Session)
			}
			fl.busy, o.step, o.lpoll = nil, 3, PurgePoll+core.Tick(m.lockRng.Below(uint64(PurgePoll)))
			m.scanLocks(o, true, out)
			m.wake(fl, out)
		case errors.Is(err, meta.ErrLocked):
			m.poll(o, fl, out)
		case err != nil:
			m.fail(o, EIO, out)
		default:
			o.step, fl.foreign = 2, true
			if o.lmode == 0 {
				m.sent(o, trace.FileFree, fl.ino, 0, 0)
			}
			m.sendTxn(o, out)
		}
	case -1:
		if o.lsess != m.cfg.Session {
			m.fail(o, EIO, out)
			return
		}
		switch {
		case fl.key == 0:
			m.note(o, trace.FileLocked, fl.ino, uint64(fl.kind|o.lmode))
			m.keyTaken(o, false, out)
		case o.lmode == 0:
			fl.releasing = nil
			m.answered(o, trace.FileUnlocked, 0)
		default:
			m.note(o, trace.FileRekeyed, fl.ino, uint64(fl.kind|o.lmode))
		}
		fl.key, fl.foreign = o.lmode, false
		m.granted(o, fl, out)
	case 3:
		m.fail(o, EAGAIN, out)
	}
}

// carry has o, which lowers fl's key, wait for a commit of the file's writes before it does, and
// reports whether o waits, its scan of the keys to go again after. The commit carries every write
// an owner of the mount made before it let go: one that locks and lets go while o waits commits
// nothing itself, o's owner still holding the key, so o commits again. A process writing under no
// lock asks for no further commit, which would never end.
func (m *Machine) carry(o *op, fl *fileLocks, out *Output) bool {
	if o.lmode == 0 && fl.key != 0 && fl.releasing == nil {
		fl.releasing = o
		m.note(o, trace.FileUnlock, fl.ino, 0)
	}
	if m.plant.freesFirst && o.lmode == 0 {
		return false
	}
	turn := fl.turn
	if m.plant.carriesOnce {
		turn = 1
	}
	if o.lmode >= fl.key && !(m.plant.carriesOnce && o.carried != 0) {
		return false
	}
	if n := m.nodes[o.req.NodeID]; o.carried != turn && n != nil && n.wrote {
		o.carried = turn
		m.ownRequest(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: o.req.NodeID, Fh: o.req.Fh}, o.now, out)
	}
	if o.carried == 0 || !m.committing(o.req.NodeID) {
		return false
	}
	o.step = 0
	fl.waiting = append(fl.waiting, o)
	return true
}

// PlantFreesFirst plants a release that ends before its commit, a lock's key freed before the writes made under it are
// committed, before the mount's first session. For the runs of other packages.
func (g *Mount) PlantFreesFirst() { g.plant.freesFirst = true }

// poll has o read the file's keys again from step 0 after a wait that doubles each time up to
// LockPollMax, letting the file's other lock requests through meanwhile.
func (m *Machine) poll(o *op, fl *fileLocks, out *Output) {
	fl.busy, o.step, o.lpoll = nil, 0, min(max(2*o.lpoll, PurgePoll), LockPollMax)
	m.scanLocks(o, true, out)
	m.wake(fl, out)
}

// settleAgain reports whether o, a settle of the session's key, goes again after its Txn met err:
// it does, polling, while err clears (a halted group's replacement, a group that left the shard
// map), since ended it leaves the key held with nothing to free it, and another node's lock of the
// file waiting on it. A refusal that never clears, of a request meta does not take, would be
// refused the same each time, so it ends the settle: the key then waits for the file's next lock
// and unlock on the mount, or a fence of the session, and the mount's dump names it.
func (m *Machine) settleAgain(o *op, err error, out *Output) bool {
	if o.req.Unique != 0 || o.req.LockOwner != 0 || !locking(o) {
		return false
	}
	fl := m.fileLocks(o.req.NodeID, lockKind(&o.req), true)
	fl.refused = err
	if !errors.Is(err, meta.ErrHalted) && !errors.Is(err, meta.ErrGroupGone) {
		return false
	}
	o.retrying = true
	m.poll(o, fl, out)
	return true
}

// retrying reports whether a settle of fl's key waits to go again: it works out the mode at step 0,
// so it covers any settle asked meanwhile.
func (m *Machine) retrying(fl *fileLocks) bool {
	return slices.ContainsFunc(m.ops, func(p *op) bool {
		return p.retrying && p.step == 0 && p.req.NodeID == fl.ino && lockKind(&p.req) == fl.kind
	})
}

// committing reports whether a commit of ino the mount started itself, to weaken a lock's key or
// deregister its open after, is still in flight: holding ino's node does not wait it out, as a commit lets go of the node
// while it reads the file's purge entry.
func (m *Machine) committing(ino uint64) bool {
	return slices.ContainsFunc(m.ops, func(p *op) bool { return ownCommit(p) && p.req.NodeID == ino })
}

func ownCommit(o *op) bool { return o.req.Unique == 0 && o.req.Opcode == fuseproto.OpFlush }

// keyTaken drops the kernel's attributes of o's file and the node's own, so its next READ, as a
// direct handle's or a copy's that no GETATTR goes before, and O_APPEND write fetch them, once the
// session takes the file's lock key. A settle, which finds the key already held, spares the
// kernel's while it holds an attribute request of the file that the kernel sent finding the ones
// it held expired (asksAttr), as Resumed does: the answer, fetched after the key, carries what the
// key's last holders let go of, and a drop would make the kernel discard it and read on with its
// old size (issue #321). A grant spares nothing: the kernel may hold an answer written before the
// key whose thread has not woken, which only a drop makes it discard.
func (m *Machine) keyTaken(o *op, settle bool, out *Output) {
	n := m.node(o.req.NodeID)
	if !m.plant.lockKeepsAttrs {
		if m.plant.keyDropsAsked || !settle || !m.asksAttr(o.req.NodeID, 0) {
			out.Replies = fuseproto.AppendInvalInode(out.Replies, o.req.NodeID, -1, 0)
		}
		n.appendFetch = true
	}
	if !m.plant.lockKeepsSize {
		n.refetch = true
		m.change(n)
	}
}

// writer is the value of the lock keys the daemon writes. A key naming another of the session's
// daemons, a predecessor, is rewritten before it is relied on, so a dead predecessor's late
// unlock, which checks its own value, deletes no key its successor holds. The value names the
// daemon, not the grant, so a live daemon's unlock resent, whose first copy applied after the
// daemon took the key again, would delete the new key: internal/driver/tcp rules that out, as only
// a shard's leader proposes, nothing forwards, and a peer's new connection replaces its old one.
func (m *Machine) writer() []byte {
	if m.plant.lockNoWriter {
		return nil
	}
	return m.lockVal
}

// granted gives o's owner its lock in memory and answers it.
func (m *Machine) granted(o *op, fl *fileLocks, out *Output) {
	w, _ := fl.after(o.req.LockOwner, &o.req)
	i := fl.owner(w.id)
	switch {
	case len(w.ranges) == 0 && i >= 0:
		fl.owners = slices.Delete(fl.owners, i, i+1)
	case len(w.ranges) == 0:
	case i >= 0:
		fl.owners[i] = w
	default:
		fl.owners = append(fl.owners, w)
	}
	fl.turn++
	m.changed = true
	m.empty(o, out)
}

// getlk answers a GETLK with a lock that conflicts with its own, unwidened: a range an owner of
// this mount holds over the bytes asked, or a live session's exclusive key, as a lock of the whole
// file by no process; or with its own as LockUnlock. A session's shared key says only that some of
// its owners read some range, so it answers no conflict: SQLite asks for its RESERVED byte to tell
// a live writer from a hot journal, and a reader's SHARED range there is neither.
func (m *Machine) getlk(o *op, out *Output) {
	if o.step == 0 {
		mode := lockMode(o.req.Lock.Type)
		if fl := m.fileLocks(o.req.NodeID, lockKind(&o.req), false); fl != nil {
			for _, w := range fl.owners {
				for _, r := range w.ranges {
					if w.id != o.req.LockOwner && !fl.closing(w.id) && r.start <= o.req.Lock.End && r.end >= o.req.Lock.Start && (mode == meta.LockExclusive || r.mode == meta.LockExclusive) {
						m.lockReply(o, fuseproto.Lock{Start: r.start, End: r.end, Type: lockType(r.mode), PID: w.pid}, out)
						return
					}
				}
			}
		}
		o.step = 1
		m.scanLocks(o, false, out)
		return
	}
	lk := o.req.Lock
	lk.Type = fuseproto.LockUnlock
	for _, h := range m.holders(o) {
		if h.Live && h.Session != m.cfg.Session && h.Mode&^meta.LockFlock == meta.LockExclusive {
			lk = fuseproto.Lock{End: 1<<63 - 1, Type: fuseproto.LockWrite}
			break
		}
	}
	m.lockReply(o, lk, out)
}

func (m *Machine) lockReply(o *op, lk fuseproto.Lock, out *Output) {
	out.Replies = fuseproto.AppendLock(out.Replies, o.req.Unique, lk)
	m.end(o, out)
}

// lockEnded hands the file's lock requests on once o, a lock request, ends: the next waits
// behind no busy one, and each SETLKW held out by an owner looks again.
func (m *Machine) lockEnded(o *op, out *Output) {
	fl := m.fileLocks(o.req.NodeID, lockKind(&o.req), false)
	if fl == nil {
		return
	}
	if fl.busy == o {
		fl.busy = nil
	}
	fl.waiting = slices.DeleteFunc(fl.waiting, func(p *op) bool { return p == o })
	m.wake(fl, out)
	m.weaken(o, fl, out)
	if len(fl.owners) == 0 && fl.key == 0 && fl.busy == nil && len(fl.waiting) == 0 && !slices.ContainsFunc(m.ops, func(p *op) bool { return p != o && locking(p) && p.req.NodeID == fl.ino && lockKind(&p.req) == fl.kind }) {
		m.locks = slices.DeleteFunc(m.locks, func(f *fileLocks) bool { return f == fl })
	}
}

// dropFlock forgets the flock r's owner holds of r's file when r upgrades it, as Linux drops a
// flock before it converts it, and reports whether it did: two shared holders converting to
// exclusive both get through in turn, where keeping the old lock while one waits makes a cycle.
// A downgrade keeps its lock, as its owner was the only holder and it commits the writes made
// under the exclusive one.
// The key keeps the old mode until r's Txn changes it, so a conversion nothing holds out stays one
// Txn, or until weaken settles it.
func (m *Machine) dropFlock(r *fuseproto.Request) bool {
	fl := m.fileLocks(r.NodeID, meta.LockFlock, false)
	if lockKind(r) == 0 || lockMode(r.Lock.Type) == 0 || fl == nil {
		return false
	}
	i := fl.owner(r.LockOwner)
	if i < 0 || fl.owners[i].mode() >= lockMode(r.Lock.Type) {
		return false
	}
	fl.owners = slices.Delete(fl.owners, i, i+1)
	fl.turn++
	m.changed = true
	return true
}

// weaken settles fl's key to what its owners hold once o, a conversion that dropped its owner's
// flock, is refused by another session's key or ends: the other node's converter would otherwise
// wait on the dropped mode. A request changing the key meanwhile may have counted the dropped
// flock, so the settling waits behind it. One held out by an owner of the mount needs none, as
// that owner holds the dropped mode too.
func (m *Machine) weaken(o *op, fl *fileLocks, out *Output) {
	if !o.dropped {
		return
	}
	o.dropped = false
	if (fl.need() < fl.key || fl.busy != nil && fl.busy != o) && !m.retrying(fl) {
		m.lockOp(fl.ino, 0, fl.kind, out)
	}
}

// need is the strongest mode fl's owners hold.
func (fl *fileLocks) need() byte {
	var need byte
	for _, w := range fl.owners {
		need = max(need, w.mode())
	}
	return need
}

func (m *Machine) wake(fl *fileLocks, out *Output) {
	ws := fl.waiting
	fl.waiting = nil
	for _, p := range ws {
		m.run(p, out)
	}
}

func locking(o *op) bool {
	switch o.req.Opcode {
	case fuseproto.OpGetlk, fuseproto.OpSetlk, fuseproto.OpSetlkw:
		return true
	}
	return false
}

// interrupt fails the SETLK or SETLKW unique names with EINTR: at once while it waits on the file, or
// once its read or Txn in flight answers and it holds no lock. One already answered is gone. One
// that, when it would fail, unlocks, asks for no more than its owner holds or lowers the session's
// key runs to its end (uninterruptible), as Linux never blocks one: its process relies on no more
// than it asked for, so failing it would keep a lock nobody lets go of, or one meta no longer
// backs. That is judged then, not as the interrupt comes, since a request of the owner's ahead of
// it, an unlock or a flock upgrade, can make it an acquire meanwhile. A call on a name ends with
// EINTR in place of its next try (run).
func (m *Machine) interrupt(unique uint64, out *Output) {
	i := slices.IndexFunc(m.ops, func(o *op) bool {
		return o.req.Unique&^fuseproto.UniqueResend == unique&^fuseproto.UniqueResend
	})
	if i < 0 {
		return
	}
	o := m.ops[i]
	o.intr = true
	if o.req.Opcode != fuseproto.OpSetlkw && o.req.Opcode != fuseproto.OpSetlk {
		return
	}
	fl := m.fileLocks(o.req.NodeID, lockKind(&o.req), false)
	if o.pending == 0 && fl != nil && slices.Contains(fl.waiting, o) && !fl.uninterruptible(&o.req) {
		m.fail(o, EINTR, out)
	}
}

// unlockOwner lets go of owner's locks of ino of kind, as a close does: every close of a process's
// file its fcntl locks, the last close of an open file its flock.
func (m *Machine) unlockOwner(ino, owner uint64, kind byte, out *Output) {
	fl := m.fileLocks(ino, kind, false)
	if fl == nil || fl.owner(owner) < 0 {
		return
	}
	// The close's own unlock may still be in flight when the open file's RELEASE comes, and the
	// owner may lock again through another open file meanwhile: the RELEASE must not find it.
	fl.owners[fl.owner(owner)].fh = 0
	m.lockOp(ino, owner, kind, out)
	m.changed = true
}

// unlockOpenFile lets go of the fcntl locks whose owner last locked through open file fh of ino, as
// its last close does: an OFD lock's owner is the open file, which no FLUSH names. A process's
// owner cannot match, since its close's FLUSH cleared its open file before any RELEASE.
func (m *Machine) unlockOpenFile(ino, fh uint64, out *Output) {
	fl := m.fileLocks(ino, 0, false)
	if fl == nil {
		return
	}
	for _, w := range slices.Clone(fl.owners) {
		if w.fh == fh {
			m.lockOp(ino, w.id, 0, out)
			m.changed = true
		}
	}
}

// lockOp starts the mount's own unlock of owner's locks of ino of kind; with owner 0, which no
// kernel owner is, it settles the file's key of kind, read back.
func (m *Machine) lockOp(ino, owner uint64, kind byte, out *Output) {
	r := fuseproto.Request{Opcode: fuseproto.OpSetlk, NodeID: ino, LockOwner: owner, Lock: fuseproto.Lock{End: 1<<64 - 1, Type: fuseproto.LockUnlock}}
	if kind != 0 {
		r.OpFlags = fuseproto.LockFlock
	}
	m.ownRequest(r, 0, out)
}

// ownRequest runs r, a request of the mount's own read at now under unique 0, which takes no
// reply, and whose Txns carry no replay key.
func (m *Machine) ownRequest(r fuseproto.Request, now int64, out *Output) {
	o := m.newOp()
	o.req, o.now = r, now
	o.fs.Volume, o.fs.Req = m.cfg.Volume, nil
	m.run(o, out)
}

// dropLocks forgets every lock of a session the mount left: its keys are free once its fence is
// acknowledged, and a request in flight under it fails. It keeps each owner's ranges as left, but
// those an unlock in flight lets go of, the kernel's or the mount's own, as its letting go came
// first. A request waiting on a file then starts over, which fails it through its left handle.
func (m *Machine) dropLocks(out *Output) {
	for _, fl := range m.locks {
		for _, w := range fl.owners {
			for _, o := range m.ops {
				if unlocking(o, fl, w.id) {
					w.set(o.req.Lock.Start, lockEnd(o.req.Lock.End), 0)
				}
			}
			for _, r := range w.ranges {
				if !m.plant.leftForgotten {
					m.leftLocks = append(m.leftLocks, Lock{Ino: fl.ino, Owner: w.id, Fh: w.fh, PID: w.pid, Start: r.start, End: r.end, Mode: fl.kind | r.mode, Left: true})
				}
			}
		}
		fl.owners, fl.key, fl.foreign, fl.adopted, fl.releasing = nil, 0, false, false, nil
	}
	for _, fl := range slices.Clone(m.locks) {
		m.wake(fl, out)
	}
}

// leave keeps locks, a predecessor's taken under a session the mount does not serve, as left.
func (m *Machine) leave(locks []Lock) {
	for _, l := range locks {
		if l.Owner != 0 && !m.plant.leftForgotten {
			l.Left = true
			m.leftLocks = append(m.leftLocks, l)
		}
	}
	m.changed = true
}

// letGo forgets the left locks r lets go of, as Linux frees them: a process's fcntl locks of a
// file at any close of it (FLUSH names the process), an open file's flock and OFD locks at its
// last close (RELEASE), and an owner's bytes at their unlock. The kernel answers an unlock of a
// lock it never held, so a process that saw its writes fail can always let go.
func (m *Machine) letGo(r *fuseproto.Request) {
	if m.plant.leftSticks {
		return
	}
	changed := false
	for i := range len(m.leftLocks) {
		l := &m.leftLocks[i]
		flock, gone := l.Mode&meta.LockFlock != 0, false
		switch r.Opcode {
		case fuseproto.OpFlush:
			gone = !flock && l.Ino == r.NodeID && l.Owner == r.LockOwner
		case fuseproto.OpRelease:
			gone = l.Ino == r.NodeID && (l.Fh == r.Fh || flock && r.OpFlags&fuseproto.ReleaseFlockUnlock != 0 && l.Owner == r.LockOwner)
		case fuseproto.OpSetlk, fuseproto.OpSetlkw:
			start, end := r.Lock.Start, lockEnd(r.Lock.End)
			if r.Lock.Type != fuseproto.LockUnlock || l.Ino != r.NodeID || l.Owner != r.LockOwner || flock != (lockKind(r) != 0) ||
				start > lockEnd(l.End) || end < l.Start {
				continue
			}
			if end < lockEnd(l.End) {
				rest := *l
				rest.Start = end + 1
				m.leftLocks = append(m.leftLocks, rest)
				l = &m.leftLocks[i]
			}
			if gone = l.Start >= start; !gone {
				l.End = start - 1
			}
			changed = true
		}
		if gone {
			l.Ino, changed = 0, true
		}
	}
	if changed {
		m.leftLocks = slices.DeleteFunc(m.leftLocks, func(l Lock) bool { return l.Ino == 0 })
		m.changed = true
	}
}

// lockEnd is a lock's last byte, the kernel's OFFSET_MAX for the end of the file as any later.
func lockEnd(end uint64) uint64 {
	if end >= 1<<63-1 {
		return 1<<64 - 1
	}
	return end
}

// changes reports whether r changes the file system.
func changes(r *fuseproto.Request) bool {
	switch r.Opcode {
	case fuseproto.OpOpen:
		return r.Flags&oTrunc != 0
	case fuseproto.OpWrite, fuseproto.OpSetattr, fuseproto.OpCreate, fuseproto.OpMknod, fuseproto.OpMkdir, fuseproto.OpSymlink,
		fuseproto.OpLink, fuseproto.OpUnlink, fuseproto.OpRmdir, fuseproto.OpRename, fuseproto.OpRename2, fuseproto.OpSetxattr,
		fuseproto.OpRemovexattr, fuseproto.OpFallocate, fuseproto.OpCopyFileRange, fuseproto.OpTmpfile:
		return true
	}
	return false
}

// Lock is a lock a successor adopting the mount takes: owner Owner's, last taken through open file
// Fh, of process PID, on bytes [Start, End] of file Ino in Mode, meta.LockFlock set for a flock; one
// of Owner 0 names a file whose lock key of kind Mode (meta.LockFlock or 0) the session may hold.
// Left marks one taken under a session the mount has left, which its owner may still rely on.
type Lock struct {
	Ino, Owner, Fh, Start, End uint64
	PID                        uint32
	Mode                       byte
	Left                       bool
}

// releasing reports o, the mount's own release of owner's locks in fl.
func releasing(o *op, fl *fileLocks, owner uint64) bool {
	return o.req.Unique == 0 && unlocking(o, fl, owner)
}

// unlocking reports whether o unlocks owner's locks of fl's file.
func unlocking(o *op, fl *fileLocks, owner uint64) bool {
	return o.req.Opcode == fuseproto.OpSetlk && o.req.Lock.Type == fuseproto.LockUnlock && o.req.NodeID == fl.ino && lockKind(&o.req) == fl.kind && o.req.LockOwner == owner
}
