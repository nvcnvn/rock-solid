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
	b = strconv.AppendInt(append(b, " waiting "...), int64(len(g.waiting)), 10)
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
		b = strconv.AppendUint(append(b, " request "...), g.txns[tok].token, 10)
		b = append(b, '\n')
	}
	b = strconv.AppendInt(append(b, "  lapse holds txns "...), int64(len(g.held)), 10)
	b = strconv.AppendInt(append(b, " writes "...), int64(len(g.writes)), 10)
	b = strconv.AppendInt(append(b, " frames "...), int64(len(g.waiting)), 10)
	b = strconv.AppendInt(append(b, " refused "...), int64(len(g.refused)), 10)
	b = append(b, '\n')
	for i := range g.adopted {
		b = append(appendHandle(append(b, "  adopted, not yet taken: "...), &g.adopted[i]), '\n')
	}
	if g.cl != nil {
		b = g.appendHeld(b)
	}
	if g.m != nil {
		b = g.m.dump(b, g.waitName)
	}
	return b
}

// appendHeld names each storage loop whose link has no room for more of the mount's writes and reads.
func (g *Mount) appendHeld(b []byte) []byte {
	g.cl.Held(func(peer core.NodeID, bytes int, since core.Tick) {
		b = strconv.AppendUint(append(b, "  link to node "...), uint64(peer.Node), 10)
		b = strconv.AppendUint(append(b, " loop "...), uint64(peer.Loop), 10)
		b = strconv.AppendInt(append(b, " has no room: "...), int64(bytes), 10)
		b = strconv.AppendUint(append(b, " bytes wait, since "...), uint64(since), 10)
		b = append(b, '\n')
	})
	return b
}

// waitName is the name of the answer token waits for: the machine's kind, unless the mount holds its
// Txn or chunk write through a lapse or holds a flush the chunk client refused for want of pool.
func (g *Mount) waitName(token uint64, kind waitKind) string {
	switch {
	case slices.ContainsFunc(g.held, func(t TxnSend) bool { return t.Token == token }):
		return "held txn"
	case slices.ContainsFunc(g.writes, func(w heldWrite) bool { return w.c.Token == token }):
		return "held chunk"
	case slices.ContainsFunc(g.refused, func(c ChunkCall) bool { return c.Token == token }):
		return "refused flush"
	}
	return waitNames[kind]
}

func (g *Mount) machineWait(token uint64) (wait, bool) {
	if g.m == nil {
		return wait{}, false
	}
	w, ok := g.m.waits[token]
	return w, ok
}

var regNames = [...]string{meta.RegOpen: "open", meta.RegRelease: "release",
	meta.RegReopen: "reopen", meta.RegReclaimed: "reclaimed", meta.RegDrained: "drained", meta.RegDraining: "draining"}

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
// session it left, which may still rely on it.
func (m *Machine) Refusing() string {
	if len(m.leftLocks) == 0 {
		return ""
	}
	l := m.leftLocks[0]
	if l.Owner == unlisted {
		b := appendIno([]byte("a program that has inode "), l.Ino)
		return string(append(b, " open may rely on a lock that the older state adopted under -adopt-older-state does not list; changes fail until such programs close their files or the mount ends"...))
	}
	b := strconv.AppendUint([]byte("pid "), uint64(l.PID), 10)
	b = appendIno(append(b, " may rely on a lock of inode "...), l.Ino)
	b = append(b, " that its session's fence lost; changes fail until it unlocks or closes the file"...)
	if len(m.leftLocks) > 1 {
		b = strconv.AppendInt(append(b, " ("...), int64(len(m.leftLocks)), 10)
		b = append(b, " locks in all)"...)
	}
	s := string(b)
	return s
}

// Dump appends the machine's state as text lines: its session, each request in hand with the step
// it is at and the answers it waits for, each file handle as a successor would adopt it (Handles) with its session, and each
// lock of a session it left that a process may still rely on, and each lock key it holds that no
// lock needs, whose settle was refused.
func (m *Machine) Dump(b []byte) []byte {
	return m.dump(b, func(_ uint64, k waitKind) string { return waitNames[k] })
}

// dump is Dump, each request's line naming the answers it waits for as name names them.
func (m *Machine) dump(b []byte, name func(token uint64, k waitKind) string) []byte {
	tokens := slices.Sorted(maps.Keys(m.waits))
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
		if o.rides {
			b = append(b, " riding a later fetch"...)
		}
		sep := " waits "
		for _, tok := range tokens {
			if w := m.waits[tok]; w.o == o {
				b = append(append(b, sep...), name(tok, w.kind)...)
				sep = ", "
			}
		}
		b = strconv.AppendUint(append(b, " session "...), o.session, 10)
		b = append(b, '\n')
	}
	for _, h := range m.Handles(nil) {
		unsynced := h.Lost && m.handles[h.Fh] != nil && m.handles[h.Fh].lost == 0
		h.Lost = h.Lost && !unsynced
		b = appendHandle(append(b, "  handle "...), &h)
		if unsynced {
			b = append(b, " Unsynced"...)
		}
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
	for _, fl := range m.locks {
		if fl.need() < fl.key && !slices.ContainsFunc(m.ops, func(p *op) bool { return locking(p) && p.req.NodeID == fl.ino && lockKind(&p.req) == fl.kind }) {
			b = appendIno(append(b, "  lock key no lock needs, its settle refused; another node's lock of the file waits until a lock here changes it or the session ends: node "...), fl.ino)
			b = strconv.AppendUint(append(b, " mode "...), uint64(fl.kind|fl.key), 10)
			if fl.refused != nil {
				b = append(append(b, " refused: "...), fl.refused.Error()...)
			}
			b = append(b, '\n')
		}
	}
	return b
}

// Oldest names the request in hand the longest, the kernel's or the machine's own, and when the
// machine took it; "" when none is. A SETLKW waiting for its holder is skipped: it waits by design
// for as long as the holder holds, often hours.
func (m *Machine) Oldest() (string, core.Tick) {
	if old := m.longest(); old != nil {
		return string(appendOpcode(nil, old.req.Opcode)), old.since
	}
	return "", 0
}

func (m *Machine) longest() *op {
	var old *op
	for _, o := range m.ops {
		if !m.waitsForHolder(o) && (old == nil || o.since < old.since) {
			old = o
		}
	}
	return old
}

// stepNames name the steps of a WRITE and of a CREATE that opens a name another node made.
var stepNames = map[int]string{writeReread: "reread", writeRaise: "raise", writeChunk: "chunk", writeLanded: "landed",
	writePurge: "purge", writeFlush: "flush", writeQuota: "quota", writeAppend: "append", writeClear: "clear", createOpen: "open", createFetch: "fetch",
	createOpened: "opened", createRegistered: "registered", stepReread: "replayed", stepShown: "shown"}

// stepName is o's step by name where it has one, else by number.
func stepName(o *op) string {
	switch {
	case o.req.Opcode == opDrain && o.step == drainWrites:
		return "writes"
	case o.req.Opcode == opDrain && o.step == drainAnswer:
		return "answer"
	case o.retrying:
		return "retry"
	case o.look.busy:
		return "look"
	case o.look.settling:
		return "settle"
	case o.clear.busy:
		return "clear"
	case stepNames[o.step] != "":
		return stepNames[o.step]
	}
	return strconv.Itoa(o.step)
}

// marks is how handle fh stands as operators read it: adopted from a predecessor, fenced (of a
// session the mount left, failing every request), lost (its next FLUSH or FSYNC fails EIO for
// writes acknowledged and lost), unreported (its next FSYNC alone does), unsynced (its file holds acknowledged writes a crash would lose)
// or unheld (released, its deregistration unanswered); "" for none of these.
func (m *Machine) marks(fh uint64) string {
	h := m.handles[fh]
	if h == nil {
		return ""
	}
	var marks []string
	n, fenced := m.nodes[h.ino], h.session != m.cfg.Session
	for _, k := range []struct {
		on   bool
		mark string
	}{{h.adopted, "adopted"}, {fenced, "fenced"}, {!fenced && h.lost != 0, "lost"},
		{!fenced && h.lost == 0 && h.owes != 0, "unreported"},
		{!fenced && h.lost == 0 && n != nil && (uncommitted(n) || n.wb.buf != core.NoBuf), "unsynced"}, {h.unheld, "unheld"}} {
		if k.on {
			marks = append(marks, k.mark)
		}
	}
	return strings.Join(marks, ", ")
}

// fact fills f's requests in hand, oldest first, and the handles with a mark, at most
// ops.MaxMountLines of each, its cache time, its handles, the bytes its write-back buffers hold and
// the file handles whose next request fails, fenced or lost (marks), and the files of losses nobody
// was told of (Losses).
func (m *Machine) fact(now core.Tick, f *ops.Mount) {
	for _, o := range m.ops {
		if len(f.Ops) == ops.MaxMountLines {
			break
		}
		f.Ops = append(f.Ops, ops.MountOp{Op: string(appendOpcode(nil, o.req.Opcode)), Inode: o.req.NodeID, Fh: o.req.Fh, Step: stepName(o),
			Pending: uint32(o.pending), AgeUs: now - min(o.since, now), Session: o.session, Handle: m.marks(o.req.Fh)})
	}
	for _, fh := range m.files {
		if mk := m.marks(fh); mk != "" && len(f.Handles) < ops.MaxMountLines {
			f.Handles = append(f.Handles, ops.MountHandle{Fh: fh, Inode: m.handles[fh].ino, Marks: mk})
		}
	}
	f.CacheUs, f.Strict, f.CacheKnown = m.cacheFor(), m.cfg.Strict, true
	f.OpenHandles, f.BufferedBytes, f.LostFiles = uint32(len(m.handles)), uint64(m.wbBytes), m.lostFiles
	f.ForgottenLosses, f.UnreadableFiles = m.forgotten, m.unreadableFiles(now, nil)
	f.ForgottenCalls = m.forgottenCalls
	for _, fh := range m.files {
		if h := m.handles[fh]; h != nil && (h.lost != 0 || h.session != m.cfg.Session) {
			f.PendingErrors++
		}
	}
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
	case opVolume:
		return append(b, "volume-record"...)
	case opSize:
		return append(b, "file-size"...)
	case opReserveInodes:
		return append(b, "reserve-inodes"...)
	case opReadFree:
		return append(b, "read-free"...)
	case opReserveSlots:
		return append(b, "reserve-slots"...)
	case opStill:
		return append(b, "still-draining"...)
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
	if h.Direct {
		b = append(b, " Direct"...)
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
			return o.session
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

// roll closes the open rate window once rateWindow has passed since it opened, and opens the next
// at now. Every count is made after a roll, so a window closed at now counted only answers within
// its rateWindow, and one rolled past twice that counted none in the window just before now.
func (g *Mount) roll(now core.Tick) {
	switch {
	case !g.rateOn:
		g.rateOn = true
	case now-g.rateAt < rateWindow:
		return
	case now-g.rateAt < 2*rateWindow:
		g.perSec, g.rateKnown = (g.answered-g.rateN)*1_000_000/uint64(rateWindow), true
		g.lat = core.LatHist{}
		if g.m != nil {
			g.lat = g.m.lat
		}
	default:
		g.perSec, g.rateKnown, g.lat = 0, true, core.LatHist{}
	}
	g.rateAt, g.rateN = now, g.answered
	if g.m != nil {
		g.m.lat = core.LatHist{}
	}
}

// Fact fills f, a node's facts of the mount at now, with what the mount itself knows: its session
// history, the locks refused, its request in hand the longest with its step, its requests in hand
// and marked handles (Machine.fact), the requests it answered and their rate and latencies, the first
// ops.MaxInHand lines of its dump, node-local locks, and, while it refuses changes, that state and why.
func (g *Mount) Fact(now core.Tick, f *ops.Mount) {
	f.LocksRefused, f.Pool = g.LocksRefused(), uint32(g.cfg.Pool)
	if h := g.history; h.Took != 0 {
		f.SessionAgeUs, f.Previous = now-min(h.Took, now), h.Previous
		if h.Fenced != 0 {
			f.PreviousFencedAgeUs = now - min(h.Fenced, now)
		}
	}
	if g.m != nil {
		if o := g.m.longest(); o != nil {
			f.Oldest, f.OldestAgeUs = string(appendOpcode(nil, o.req.Opcode))+" at step "+stepName(o), now-min(o.since, now)
		}
		g.m.fact(now, f)
	}
	g.roll(now)
	f.Answered, f.AnsweredPerSec, f.RateKnown = g.answered, g.perSec, g.rateKnown
	for i, c := range g.lat.Hist {
		if c != 0 {
			f.Latency = append(f.Latency, ops.LatencyCount{FloorUs: core.LatFloor(i), Count: c})
		}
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

// LocksRefused counts the times another session's lock key refused a lock request, a waiting
// SETLKW once per try.
func (m *Machine) LocksRefused() uint64 { return m.locksRefused }
