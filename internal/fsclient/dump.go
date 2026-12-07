package fsclient

import (
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
)

// Dump appends the mount's state as text lines, for a failed run's report: its session, the one it
// resumed and whether that is settled, its lease's end, the Reads it sent and holds, its Txns in
// flight, the handles a predecessor listed that the machine has yet to take, then the machine's.
func (g *Mount) Dump(b []byte) []byte {
	b = strconv.AppendUint(append(b, "  mount inc "...), g.inc, 10)
	b = strconv.AppendUint(append(b, " session "...), g.session, 10)
	b = strconv.AppendUint(append(b, " resumed "...), g.resumed, 10)
	b = strconv.AppendUint(append(b, " resumed-inc "...), g.resumedInc, 10)
	if g.unsettled {
		b = append(b, " unsettled"...)
	} else {
		b = append(b, " settled"...)
	}
	b = strconv.AppendUint(append(b, " dead "...), g.dead, 10)
	b = strconv.AppendUint(append(b, " fenced "...), g.fenced, 10)
	b = strconv.AppendUint(append(b, " lease-until "...), uint64(g.until), 10)
	b = append(b, '\n')
	for _, tok := range slices.Sorted(maps.Keys(g.reads)) {
		b = g.appendRead(append(b, "  read sent "...), g.reads[tok])
	}
	for _, s := range g.parked {
		b = g.appendRead(append(b, "  read parked "...), s)
	}
	for _, s := range g.polls {
		b = g.appendRead(append(b, "  read polled "...), s)
	}
	for _, tok := range slices.Sorted(maps.Keys(g.txns)) {
		b = strconv.AppendUint(append(b, "  txn sent "...), tok, 10)
		b = strconv.AppendUint(append(b, " request "...), g.txns[tok], 10)
		b = append(b, '\n')
	}
	b = strconv.AppendInt(append(b, "  lapse holds txns "...), int64(len(g.held)), 10)
	b = strconv.AppendInt(append(b, " writes "...), int64(len(g.writes)), 10)
	b = strconv.AppendInt(append(b, " frames "...), int64(len(g.waiting)), 10)
	b = append(b, '\n')
	for i := range g.adopted {
		b = append(appendHandle(append(b, "  adopted, not yet taken: "...), &g.adopted[i]), '\n')
	}
	if g.m != nil {
		b = g.m.Dump(b)
	}
	return b
}

func (g *Mount) machineWait(token uint64) (wait, bool) {
	if g.m == nil {
		return wait{}, false
	}
	w, ok := g.m.waits[token]
	return w, ok
}

var regNames = [...]string{meta.RegOpen: "open", meta.RegRelease: "release",
	meta.RegReopen: "reopen", meta.RegReclaimed: "reclaimed", meta.RegDrained: "drained"}

// appendRead names read s by its token and either the metadata group a reclaim re-registers in or
// the slot of the machine's request the read answers.
func (g *Mount) appendRead(b []byte, s *sentRead) []byte {
	b = strconv.AppendUint(append(b, "token "...), s.token, 10)
	if s.group != 0 {
		b = strconv.AppendUint(append(b, " reclaim group "...), s.group, 10)
	} else if w, ok := g.machineWait(s.token); ok {
		b = strconv.AppendInt(append(b, " slot "...), int64(w.slot), 10)
	}
	if s.rd.Reg != meta.RegNone && int(s.rd.Reg) < len(regNames) {
		b = append(append(b, " reg "...), regNames[s.rd.Reg]...)
		b = strconv.AppendUint(append(b, " session "...), s.rd.Session, 10)
		b = strconv.AppendUint(append(b, " term "...), s.rd.Term, 10)
	}
	b = strconv.AppendQuote(append(b, " start "...), string(s.rd.Start))
	return append(b, '\n')
}

// Refusing says why the mount refuses changes, "" while it does not: the process of a lock of a
// session it left, which still relies on it.
func (m *Machine) Refusing() string {
	if len(m.leftLocks) == 0 {
		return ""
	}
	l := m.leftLocks[0]
	b := strconv.AppendUint([]byte("pid "), uint64(l.PID), 10)
	b = appendIno(append(b, " relies on a lock of inode "...), l.Ino)
	b = append(b, " that its session's fence lost; changes fail until it unlocks or closes the file"...)
	if len(m.leftLocks) > 1 {
		b = strconv.AppendInt(append(b, " ("...), int64(len(m.leftLocks)), 10)
		b = append(b, " locks in all)"...)
	}
	s := string(b)
	return s
}

// Dump appends the machine's state as text lines: its session, each request in hand with the step
// it is at, each file handle as a successor would adopt it (Handles) with its session, and each
// lock of a session it left that a process may still rely on.
func (m *Machine) Dump(b []byte) []byte {
	b = strconv.AppendUint(append(b, "  machine session "...), m.cfg.Session, 10)
	b = strconv.AppendInt(append(b, " lease-left "...), int64(m.left), 10)
	b = strconv.AppendInt(append(b, " blocked "...), int64(len(m.blocked)), 10)
	b = strconv.AppendInt(append(b, " parked "...), int64(len(m.parked)), 10)
	b = strconv.AppendInt(append(b, " behind "...), int64(len(m.behind)), 10)
	b = append(b, '\n')
	for _, o := range m.ops {
		b = append(b, "  op "...)
		b = appendOpcode(b, o.req.Opcode)
		b = strconv.AppendUint(append(b, " 0x"...), o.req.Unique, 16)
		b = appendIno(append(b, " node "...), o.req.NodeID)
		b = strconv.AppendUint(append(b, " fh "...), o.req.Fh, 10)
		b = strconv.AppendInt(append(b, " step "...), int64(o.step), 10)
		b = strconv.AppendInt(append(b, " pending "...), int64(o.pending), 10)
		b = strconv.AppendUint(append(b, " session "...), o.mreq.Session, 10)
		b = append(b, '\n')
	}
	for _, h := range m.Handles(nil) {
		b = appendHandle(append(b, "  handle "...), &h)
		b = strconv.AppendUint(append(b, " session "...), m.handleSession(h.Fh), 10)
		b = append(b, '\n')
	}
	for _, l := range m.leftLocks {
		b = appendIno(append(b, "  left lock, changes refused until it is let go: node "...), l.Ino)
		b = strconv.AppendUint(append(b, " owner "...), l.Owner, 10)
		b = strconv.AppendUint(append(b, " fh "...), l.Fh, 10)
		b = strconv.AppendUint(append(b, " pid "...), uint64(l.PID), 10)
		b = append(b, '\n')
	}
	return b
}

// Oldest names the request in hand the longest and when the machine took it (Machine.Oldest);
// "" before the kernel's INIT made the machine.
func (g *Mount) Oldest() (string, core.Tick) {
	if g.m == nil {
		return "", 0
	}
	return g.m.Oldest()
}

// Oldest names the request in hand the longest, the kernel's or the machine's own, and when the
// machine took it; "" when none is. A SETLKW waiting for its holder is skipped: it waits by design
// for as long as the holder holds, often hours.
func (m *Machine) Oldest() (string, core.Tick) {
	var old *op
	for _, o := range m.ops {
		if m.waitsForHolder(o) {
			continue
		}
		if old == nil || o.since < old.since {
			old = o
		}
	}
	if old == nil {
		return "", 0
	}
	return string(appendOpcode(nil, old.req.Opcode)), old.since
}

// waitsForHolder reports whether o is a SETLKW held out by a lock of this mount or refused by
// another session's key.
func (m *Machine) waitsForHolder(o *op) bool {
	if o.req.Opcode != fuseproto.OpSetlkw {
		return false
	}
	if o.lpoll != 0 {
		return true
	}
	fl := m.fileLocks(o.req.NodeID, lockKind(&o.req), false)
	return fl != nil && slices.Contains(fl.waiting, o)
}

func appendOpcode(b []byte, c fuseproto.Opcode) []byte {
	switch c {
	case opSum:
		return append(b, "usage-sum"...)
	case opReserveInodes:
		return append(b, "reserve-inodes"...)
	case opReadFree:
		return append(b, "read-free"...)
	case opReserveSlots:
		return append(b, "reserve-slots"...)
	case opDrain:
		return append(b, "drain"...)
	}
	return c.AppendName(b)
}

func appendHandle(b []byte, h *Handle) []byte {
	b = strconv.AppendUint(append(b, "fh "...), h.Fh, 10)
	b = appendIno(append(b, " node "...), h.Ino)
	b = strconv.AppendUint(append(b, " open 0x"...), h.Open, 16)
	if h.Failed != 0 {
		b = strconv.AppendUint(append(b, " failed 0x"...), h.Failed, 16)
	}
	if h.Fenced {
		b = append(b, " Fenced"...)
	}
	if h.Lost {
		b = append(b, " Lost"...)
	}
	if h.Wrote {
		b = append(b, " Wrote"...)
	}
	if h.Unheld {
		b = append(b, " Unheld"...)
	}
	return b
}

// handleSession is the session handle fh was opened under, or, for a RELEASE in hand, the one the
// RELEASE arrived under.
func (m *Machine) handleSession(fh uint64) uint64 {
	if h := m.handles[fh]; h != nil {
		return h.session
	}
	for _, o := range m.ops {
		if o.req.Opcode == fuseproto.OpRelease && o.req.Fh == fh {
			return o.mreq.Session
		}
	}
	return 0
}

// appendIno appends inode ino as every report prints one, in hex after 0x.
func appendIno(b []byte, ino uint64) []byte { return strconv.AppendUint(append(b, "0x"...), ino, 16) }

// NodeLocalLocks reports a mount whose INIT left locks to the node's kernel, as an older daemon
// negotiated it: they exclude nothing across nodes until the volume is mounted again.
func (g *Mount) NodeLocalLocks() bool {
	const both = fuseproto.FlagPosixLocks | fuseproto.FlagFlockLocks
	return g.inited && g.params.Daemon.Flags&both != both
}

// Fact fills f, a node's facts of the mount at now, with what the mount itself knows: its session
// history, the locks refused, its request in hand the longest and the first ops.MaxInHand lines of
// its dump, node-local locks, and, while it refuses changes, that state and why.
func (g *Mount) Fact(now core.Tick, f *ops.Mount) {
	f.LocksRefused = g.LocksRefused()
	if h := g.history; h.Took != 0 {
		f.SessionAgeUs, f.Previous = now-min(h.Took, now), h.Previous
		if h.Fenced != 0 {
			f.PreviousFencedAgeUs = now - min(h.Fenced, now)
		}
	}
	if op, since := g.Oldest(); op != "" {
		f.Oldest, f.OldestAgeUs = op, now-min(since, now)
	}
	for l := range strings.Lines(string(g.Dump(nil))) {
		if len(f.InHand) == ops.MaxInHand {
			break
		}
		f.InHand = append(f.InHand, strings.TrimSpace(l))
	}
	if why := g.Refusing(); why != "" {
		f.State, f.Error = "refusing changes", why
	}
	if g.NodeLocalLocks() {
		f.Locks = "node-local until remount"
	}
}
