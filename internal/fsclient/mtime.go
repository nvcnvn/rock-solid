package fsclient

import (
	"cmp"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// SyncTimer is a Mount's timer for the commits its machine makes of files kept open (Machine.SyncDue).
const SyncTimer core.TimerID = 0x6d74696d

const (
	// mtimeStep is how far, in nanoseconds, the last write is past the mtime a stat was shown before a stat is
	// shown its time: each new one costs the file the kernel's pages of it.
	mtimeStep = 1_000_000_000
	// syncAfter is how long after a write that extended its file the size and mtime are committed with no fsync or
	// close, and syncRounds how many times that it takes for writes inside the size: a commit costs the node the
	// kernel's pages of the file, and a database that writes in place lives by those.
	syncAfter  = core.Tick(30_000_000)
	syncRounds = 10
	// syncsAtOnce bounds the commits of the mount's own under way for it.
	syncsAtOnce = 64
)

// unsyncedFile is a file written through handle fh, whose writes are looked at at due, rounds times before.
type unsyncedFile struct {
	ino, fh uint64
	due     core.Tick
	rounds  int
}

// wroteUnsynced has ino, written through fh, looked at in syncAfter unless it is to be already.
func (m *Machine) wroteUnsynced(n *node, ino, fh uint64) {
	if !n.syncs {
		m.look(n, unsyncedFile{ino: ino, fh: fh})
	}
}

// look has f looked at in syncAfter.
func (m *Machine) look(n *node, f unsyncedFile) {
	n.syncs, f.due = true, m.tick+cmp.Or(m.cfg.syncAfter, syncAfter)
	m.unsyncedFiles = append(m.unsyncedFiles, f)
}

// SyncDue is when SyncUnsynced is to be called next, 0 for not before the machine's next call.
func (m *Machine) SyncDue() core.Tick {
	due := m.unsyncedDue()
	for _, at := range [...]core.Tick{m.holdsEnd(), m.looksAt} {
		if due == 0 || at != 0 && at < due {
			due = at
		}
	}
	return due
}

func (m *Machine) unsyncedDue() core.Tick {
	if m.unsyncedGone == len(m.unsyncedFiles) || m.syncing >= syncsAtOnce {
		return 0
	}
	return max(m.unsyncedFiles[m.unsyncedGone].due, 1)
}

// SyncUnsynced commits, as an fsync does but answering nobody, the files with writes uncommitted for
// syncAfter, or syncRounds times that, so that other nodes see their size and mtime move. A file with
// no such write is not in the list, so an idle one costs nothing. And the answers a grant held for grantHold go on, and lookForNames looks.
func (m *Machine) SyncUnsynced(ctx *core.Context, out *Output) {
	m.pool, m.tick = ctx.Pool, ctx.Now
	m.letBehind(out)
	m.lookForNames(out)
	for at := m.unsyncedDue(); at != 0 && at <= m.tick; at = m.unsyncedDue() {
		f := m.unsyncedFiles[m.unsyncedGone]
		if m.unsyncedGone++; 2*m.unsyncedGone >= len(m.unsyncedFiles) {
			m.unsyncedFiles, m.unsyncedGone = slices.Delete(m.unsyncedFiles, 0, m.unsyncedGone), 0
		}
		n := m.nodes[f.ino]
		if n == nil {
			continue
		}
		n.syncs = false
		if !n.wrote || n.lost || !m.writable(&f) {
			continue
		}
		f.rounds++
		noClock := n.lastWrite == 0 && m.wall == 0 // A predecessor's write, and no request yet to take the clock's time from.
		if noClock || n.written <= n.attr.Size && f.rounds < syncRounds {
			m.look(n, f)
			continue
		}
		o := m.newOp()
		o.req, o.now, o.syncs = fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: f.ino, Fh: f.fh}, m.wall, true
		o.fs.Volume, o.fs.Req = m.cfg.Volume, nil
		m.syncing++
		m.run(o, out)
	}
}

// writable has f name a handle of its file open under the session, by which a fence of the session ends the
// commit, and reports whether there is one.
func (m *Machine) writable(f *unsyncedFile) bool {
	open := func(fh uint64) bool {
		h := m.handles[fh]
		return h != nil && h.ino == f.ino && h.session == m.cfg.Session
	}
	if open(f.fh) {
		return true
	}
	i := slices.IndexFunc(m.files, open)
	if i >= 0 {
		f.fh = m.files[i]
	}
	return i >= 0
}

// unsyncedFailed notes that o, a commit SyncUnsynced started, failed. It ends no claim, as nobody let go of the
// file: the writes stay for the next fsync or close, or for another try.
func (m *Machine) unsyncedFailed(o *op) {
	if n := m.nodes[o.req.NodeID]; n != nil && n.wrote && !n.lost {
		m.wroteUnsynced(n, o.req.NodeID, o.req.Fh)
	}
}

// showWrites has n's attributes show the time of its last write, though no commit carried it yet, to a stat,
// once that is mtimeStep past what they show. A read alone does not call it, as the pages it would drop are
// the ones it is to read. A file system with times of whole seconds is as late.
func (m *Machine) showWrites(n *node) {
	last := n.attr.Mtime
	if !n.hidden {
		last = max(last, n.reported)
	}
	if n.wrote && n.lastWrite-last >= cmp.Or(m.cfg.mtimeStep, mtimeStep) {
		n.reported = meta.Mtime(max(n.attr.Mtime, n.reported), n.lastWrite, 0)
		n.hidden, n.owed = false, false
	}
}
