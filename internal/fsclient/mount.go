package fsclient

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// MountTimer is a Mount's meta router's timer.
const MountTimer core.TimerID = 0x66757365

// PollTimer is a Mount's timer for the Reads its machine polls.
const PollTimer core.TimerID = 0x706f6c6c

// MountOutput is what one call into a Mount emits: Replies, FUSE reply frames back to back, each
// starting with its length; Data, each a frame at the start of a pool buffer; the Openers whose
// credentials the machine waits for; and Actions. The driver hands it to Flush and then executes
// Actions.
type MountOutput struct {
	Actions []core.Action
	Replies []byte
	Data    []core.IOBuf
	Openers []Opener
}

// Reset empties the output for reuse.
func (o *MountOutput) Reset() {
	o.Actions, o.Replies, o.Data, o.Openers = o.Actions[:0], o.Replies[:0], o.Data[:0], o.Openers[:0]
}

// Mount is the half of one FUSE mount's daemon that does no I/O: it serves the kernel's request
// frames with a Machine and makes the calls that machine asks for, its Txns and Reads through a
// meta.Client and its chunk I/O through the chunk client of the session it holds, one client per
// session. It runs on a loop that hosts no MetaStore replica, so it never sends to its own ID.
type Mount struct {
	cfg     Config
	inc     uint64
	m       *Machine
	mc      *meta.Client
	cl      *chunkstore.Client
	floor   uint64
	session uint64
	table   chunkstore.Table
	disks   []meta.DiskAddr
	mapped  bool
	smap    meta.ShardMap
	txns    map[uint64]sentTxn
	reads   map[uint64]*sentRead
	free    []*sentRead
	rq      fuseproto.Request
	fetch   uint64
	out     *MountOutput
	plant   plants
	outs    stack[Output]
	routs   stack[meta.RouterOutput]
	couts   stack[chunkstore.ClientOutput]

	// reclaims are the re-registrations new owners asked for, and key and end a re-registration's
	// bounds. parked are releases held until the re-registration of their file in flight is answered,
	// so that none reaches the owner ahead of it.
	reclaims []reclaim
	key, end []byte
	parked   []*sentRead
	// polls are the Reads held for PollTimer, armed at pollAt.
	polls  []*sentRead
	pollAt core.Tick

	// until is when the session lease ends on CLOCK_BOOTTIME. waiting are the requests read since it
	// ended, or before the volume's record gave the pool. writes are the chunk writes asked for since,
	// each with its data copied off the pool, which may be exhausted in a long lapse, and held the
	// Txns the machine built since. dead is a session an owner refused as fenced, which holds no lease
	// again, and fenced the same until Fenced reports it.
	until        core.Tick
	waiting      []waitingFrame
	writes       []heldWrite
	held         []TxnSend
	dead, fenced uint64
	// gone is set once the kernel ended the connection (Gone).
	gone bool
	// history is the session before this one and when the mount took this one and learned its fence.
	history SessionHistory
	deadAt  core.Tick

	// refused are the flushes the chunk client refused for want of pool, sent again at the next
	// SetSession; their Data, the machine's buffer, lives until they complete.
	refused []ChunkCall
	// resumed is the session a predecessor held, which the mount took over under incarnation
	// resumedInc, unsettled until every storage node refuses the older incarnations' writes;
	// resumedFloor is the predecessor's lock floor (LockFloor).
	resumed, resumedInc, resumedFloor uint64
	unsettled                         bool
	// tab is the newest session table the node handed the mount, and entered the version of the first
	// that showed the mount's predecessor gone, its last session or the start before this one: no Txn
	// or Read goes before it, and each names it, so that none the predecessor sent lands after.
	tab     *chunkstore.SessionTable
	entered uint64
	// slept is the Sleep the kernel's attributes are good for (Sleep); woke is set by a drop of
	// them until the flush that writes it.
	slept Sleep
	// resumedSent are the sessions the predecessor left with requests in hand (FirstSent),
	// resumedAppends its Appends, until the machine takes them.
	resumedSent    []FirstSent
	resumedAppends []Append
	woke           bool
	// queued is the last unique the kernel had queued when the mount took a predecessor's session (attrRequest).
	queued uint64
	// adopted is the handles the predecessor gave the kernel, until the machine takes them.
	adopted    []Handle
	unreported []Unreported
	// kept are the entries of the kept area the predecessor's state counts, until the machine takes them, and
	// resumedKept says that it named a generation, so that the Lost of adopted is what adoptKept reads it as.
	kept        []Entry
	keptPool    core.PoolID
	resumedKept bool
	// adoptedLocks is the locks the predecessor's owners held, until the machine takes them.
	adoptedLocks []Lock

	// params are the INIT the mount negotiated, once inited.
	params fuseproto.Params
	inited bool
	// asking is set while a read of the volume's record is in flight, and missing says why the last
	// read gave no pool.
	asking  bool
	missing string
	// answered counts the requests the mount answered; perSec is their rate over the last whole
	// rateWindow that ended (roll), once rateKnown; rateAt and rateN are the open window's start and count there,
	// and lat the latencies of the requests the machine finished in that last whole window.
	answered, rateN, perSec uint64
	lat                     core.LatHist
	rateAt                  core.Tick
	rateOn, rateKnown       bool
}

// rateWindow is the span a mount's answered rate is taken over.
const rateWindow = core.Tick(10_000_000)

// waitingFrame is a request frame read at wall-clock time now while the lease had lapsed.
type waitingFrame struct {
	now   int64
	frame []byte
}

// heldWrite is a chunk write asked for while the lease had lapsed, its Data a copy in data.
type heldWrite struct {
	c    ChunkCall
	data []byte
}

// sentRead is a Read in flight, kept by the mount since the router keeps a pointer to it: the
// machine's under its token, or a step of group's re-registration.
type sentRead struct {
	token, group uint64
	rd           meta.Read
	// due is when a polled Read goes.
	due core.Tick
	// record marks the read of the volume's record.
	record bool
}

// sentTxn is a Txn in flight: the machine's token and the session it was sent under.
type sentTxn struct{ token, session uint64 }

// reclaim is a new owner's ask that the mount re-register its opens of group: the newest term
// asked, whether an ask came since the re-registration in flight started and the term it started
// for, the inodes it has yet to re-register, whether a step of it is in flight, and the key of
// the file whose re-registration is. An owner asks until it hears the end, which counts only for
// the term the re-registration started for.
type reclaim struct {
	group, term, at uint64
	asked, busy     bool
	inos            []uint64
	reopen          []byte
}

// stack hands each nested call an output of its own, as answers handed out inline call back in.
type stack[T any] struct {
	s []*T
	n int
}

func (s *stack[T]) get() *T {
	if s.n == len(s.s) {
		s.s = append(s.s, new(T))
	}
	s.n++
	return s.s[s.n-1]
}

func (s *stack[T]) put() { s.n-- }

// NewMount is a mount of cfg, whose Session SetSession sets, in start inc of the process, which
// differs between starts (meta.NewClient); it has no session, shard map or table yet.
func NewMount(cfg Config, inc uint64) *Mount {
	r, err := meta.NewRouter(&meta.ShardMap{Groups: []meta.Group{{ID: 1}, {ID: 2, Start: []byte{meta.SpaceCtl + 1}}}}, MountTimer)
	if err != nil {
		panic(err)
	}
	return &Mount{cfg: cfg, inc: inc, mc: meta.NewClient(r, inc), txns: map[uint64]sentTxn{}, reads: map[uint64]*sentRead{}}
}

// SetGrants makes the mount buffer WRITEs under the node's space grants g, in up to writeBack bytes
// of its loop's pool.
func (g *Mount) SetGrants(gc *meta.GrantClient, writeBack int) {
	if g.cfg.Grants == nil {
		for _, e := range g.kept {
			gc.Adopt(g.keptPool, blocks(e.Base, e.Hi))
		}
	}
	g.cfg.Grants, g.cfg.WriteBack = gc, writeBack
	if g.m != nil {
		g.m.cfg.Grants, g.m.cfg.WriteBack = gc, writeBack
	}
}

// Ready reports whether the mount can serve: it holds a session, a shard map and its volume's pool.
func (g *Mount) Ready() bool { return g.m != nil && g.mapped && g.cfg.Pool != 0 }

// WantsTable reports that the mount holds no placement table, or its chunk client waits for a newer one.
func (g *Mount) WantsTable() bool { return g.table.Epoch == 0 || g.fetch > g.table.Epoch }

// SetSession takes the node's session, 0 keeping the one it holds, and its lease's time left, 0
// while none runs. It comes first in a pass, before anything that could make the old client send,
// and frees the chunk client's buffers kept for writes answered in an earlier pass.
// The mount serves no request, sends no chunk write or Txn and answers no READ with what its
// chunks read while the lease has lapsed, holding them until it runs again: the session's fence
// comes once the lease ran out, after which its owner may end a drain the mount did not answer
// and free a file it has open, so a size commit could claim bytes a purge zeroed and a read find
// them. It drops none of the kernel's cache then: no timeout it gave reaches past the lease, and
// a drop would make the kernel discard the answer to an attribute request it sent before
// (attr_version). Once the lease runs again, whether or not a pass saw it lapse, the machine
// gives the kernel no attributes read before (Machine.Leased).
func (g *Mount) SetSession(ctx *core.Context, session uint64, left core.Tick, out *MountOutput) {
	g.out = out
	if session != 0 && session != g.session {
		g.take(ctx, session)
	}
	lapsed := ctx.Now >= g.until
	g.until = ctx.Now
	if g.cl != nil {
		g.cl.Release(ctx)
	}
	g.askVolume(ctx)
	g.wakeIncListed(ctx)
	if left == 0 || g.session == g.dead || g.unsettled && !g.plant.noIncFence || !g.succeeds() || g.resumed != 0 && !g.mapped {
		return
	}
	g.until += left
	if g.m != nil && lapsed {
		g.feed(ctx, func(o *Output) { g.m.Leased(ctx, o) })
	}
	for i := range g.writes {
		g.chunk(ctx, &g.writes[i].c)
	}
	g.writes = g.writes[:0]
	n := len(g.refused)
	for i := 0; i < n; i++ {
		g.chunk(ctx, &g.refused[i])
	}
	g.refused = append(g.refused[:0], g.refused[n:]...)
	for _, s := range g.held {
		g.txn(ctx, s)
	}
	g.held = g.held[:0]
	g.replay(ctx)
}

// replay serves the requests held while the lease had lapsed or the volume's pool was unknown,
// those the kernel resent first and in the order it first sent them, by unique: it resends them in
// its processing hash's order (fuse_resend), so a READ could overtake the WRITE of its bytes it
// must wait for (Machine.read).
func (g *Mount) replay(ctx *core.Context) {
	if g.cfg.Pool == 0 {
		return
	}
	if !g.plant.resentUnsorted {
		slices.SortStableFunc(g.waiting, func(a, b waitingFrame) int { return cmp.Compare(resentOrder(a.frame), resentOrder(b.frame)) })
	}
	for i := range g.waiting {
		if err := g.Request(ctx, g.waiting[i].now, g.waiting[i].frame, g.out); err != nil {
			panic(fmt.Sprintf("fsclient: a held request: %v", err))
		}
	}
	g.waiting = g.waiting[:0]
	g.releaseGone(ctx)
}

// Resume takes over session from a predecessor that negotiated INIT p, under incarnation inc,
// before the session's first SetSession. Until Settled, the mount holds every request and answers
// no drain, as while its lease has lapsed: its predecessor's chunk writes may still land, so none
// of its files may close and no drain may count them done. It holds the requests until it has a
// shard map too, as the kernel resends them at once, and serves those it resent in the order it
// first sent them (replay); the caller reads them all before the first SetSession. It numbers its
// handles from inc, a start time in microseconds, above every handle the predecessor gave the
// kernel: each took an open's registration, far longer than a microsecond, since the
// predecessor's own start. The machine takes handles and locks, those the predecessor listed
// (Handles, Locks), as its own, and the predecessor's lock floor (LockFloor), which its writes and
// reads name from the first, before a lock request's scan reads the floor again.
//
// A successor whose predecessor's state carried a Sleep (ResumeSleep) the host has slept past
// drops, as Resumed does, the kernel's attributes of every file it adopts, a fenced one's too: the
// predecessor's resume may have died before its drop reached the kernel, which would trust them
// past the lease.
func (g *Mount) Resume(session, inc uint64, p fuseproto.Params, handles []Handle, locks []Lock, floor uint64) {
	g.resumed, g.resumedInc, g.unsettled = session, inc, true
	g.params, g.inited = p, true
	g.adopted, g.adoptedLocks = handles, locks
	if !g.plant.floorHandoffLost {
		g.resumedFloor = floor
	}
}

// ResumeSleep hands a mount that resumed a predecessor's session the Sleep its predecessor's state
// carried, before the session's first SetSession.
func (g *Mount) ResumeSleep(s Sleep) { g.slept = s }

// Sleep is what the mount's state carries for a successor: where the host's suspends had brought
// its clocks when the kernel last held no attributes the mount gave before one. A resume's drop
// moves it on once written (Flush), so a successor of a crash before that drops them again.
func (g *Mount) Sleep() Sleep { return g.slept }

// Session is the session the mount serves under, or resumes before the first SetSession; 0 before
// either.
func (g *Mount) Session() uint64 {
	if g.session == 0 {
		return g.resumed
	}
	return g.session
}

// Settled takes the node's word that every storage node refuses the resumed session's older
// incarnations; the next SetSession serves what the mount held.
func (g *Mount) Settled() { g.unsettled = false }

// Params are the INIT parameters the mount negotiated, false before the kernel's INIT: a
// successor adopting the mount checks them (Adopt).
func (g *Mount) Params() (fuseproto.Params, bool) { return g.params, g.inited }

// Refusing says why the mount refuses changes, "" while it does not (Machine.Refusing).
func (g *Mount) Refusing() string {
	if g.m == nil {
		return ""
	}
	return g.m.Refusing()
}

// LocksRefused counts the times another session's lock key refused a lock request.
func (g *Mount) LocksRefused() uint64 {
	if g.m == nil {
		return 0
	}
	return g.m.LocksRefused()
}

// take starts the machine on the first session and a chunk client for each new one: a fence
// starts a new session, whose incarnation is 1, and a resumed one runs under its new incarnation.
// The old session's chunk writes held while its lease lapsed fail with EIO first, with any chunk
// call the machine makes before the new client is in place, rather than go to the old client:
// abandoned in this pass, it would free the buffer its send names before the pass's sends are
// made. Its held Txns fail once the machine took the new session, so none is
// sent under the new one and a reservation one ends asks again under it; its chunk I/O in flight
// fails with EIO too, and the new client numbers its requests above the old one's, whose late
// answers arrive on the same connections. The first numbers them from the start's inc, below the
// bit reads set, as the meta client does: a restarted daemon's node keeps its address, so a
// device's late answer to a write of the dead start arrives at this one. Releases held behind the old session's
// re-registrations go at once. The machine adopts its predecessor's handles, all Fenced when the
// resumed session was refused: the owner no longer counts their opens, and no older incarnation of
// the new session can write, so it serves unsettled. It adopts the predecessor's locks only under
// the resumed session: a fence freed the old one's keys.
func (g *Mount) take(ctx *core.Context, session uint64) {
	old := g.cl
	g.cl = nil
	for i, j := 0, 0; i < len(g.writes) || j < len(g.refused); {
		if i < len(g.writes) {
			g.failed(ctx, &g.writes[i].c)
			i++
		} else {
			g.failed(ctx, &g.refused[j])
			j++
		}
	}
	g.writes, g.refused = g.writes[:0], g.refused[:0]
	if g.session != 0 {
		g.history.Previous, g.history.Fenced = g.session, 0
		if g.session == g.dead {
			g.history.Fenced = g.deadAt
		}
	}
	g.history.Took, g.entered = ctx.Now, 0
	prev := g.Session()
	g.session, g.reclaims = session, g.reclaims[:0]
	if !g.slept.Known {
		g.slept = Sleep{Slept: ctx.Slept, Marker: ctx.Marker, Known: true}
	}
	first := g.m == nil
	if first {
		cfg := g.cfg
		cfg.Session, cfg.Pool = session, cmp.Or(cfg.Pool, g.keptPool)
		g.m = New(cfg)
		g.m.nextFh, g.m.lockVal, g.m.inc = g.resumedInc, binary.BigEndian.AppendUint64(nil, g.resumedInc), g.resumedInc
		g.m.floor, g.m.gen, g.m.firstSent, g.m.plant = g.resumedFloor, g.smap.Generation(), g.resumedSent, g.plant
		g.m.adoptAppends(g.resumedAppends)
	}
	g.leaves(prev)
	g.feed(ctx, func(o *Output) { g.m.SetSession(session, o) })
	if session != g.resumed {
		g.unsettled = false
	}
	var dropped []Entry
	if g.adopted != nil || g.resumedKept {
		if session != g.resumed {
			for i := range g.adopted {
				g.adopted[i].Fenced = true
			}
		}
		if g.resumedKept {
			g.feed(ctx, func(o *Output) { dropped = g.m.adoptKept(g.adopted, g.kept, session != g.resumed, o) })
		} else {
			g.feed(ctx, func(o *Output) { g.m.adopt(g.adopted, o) })
		}
		g.adopted, g.kept = nil, nil
	}
	if first {
		g.m.adoptUnreported(g.unreported)
		g.unreported = nil
	}
	if g.adoptedLocks != nil && session == g.resumed {
		g.feed(ctx, func(o *Output) { g.m.adoptLocks(g.adoptedLocks, o) })
	} else if g.adoptedLocks != nil {
		g.m.leave(g.adoptedLocks)
	}
	g.adoptedLocks = nil
	if g.resumedKept {
		g.m.dropKept(dropped, session != g.resumed)
		g.resumedKept = false
	}
	if first && (ctx.Slept-g.slept.Slept >= core.ResumeThreshold || ctx.Marker != g.slept.Marker || g.plant.dropEveryTake) {
		g.dropFiles(g.out)
	}
	n := len(g.held)
	for i := range n {
		tok := g.held[i].Token
		g.feed(ctx, func(o *Output) { g.m.TxnDone(ctx, tok, nil, meta.ErrFenced, o) })
	}
	g.held = append(g.held[:0], g.held[n:]...)
	base := core.RequestID(g.inc<<32) &^ (1 << 63)
	if old != nil && !g.plant.noIDBase {
		base = old.LastID()
	}
	g.cl = chunkstore.NewClient(chunkstore.ClientConfig{Session: session, Incarnation: g.start(session), IDBase: base})
	if old != nil {
		g.cl.InheritMade(old)
	}
	g.cl.SetFloor(g.floor)
	g.setAddrs()
	if g.table.Epoch != 0 {
		t := g.table
		g.chunked(ctx, func(o *chunkstore.ClientOutput) { g.cl.SetTable(ctx, t, o) })
	}
	if old != nil && !g.plant.noAbandon {
		g.chunked(ctx, func(o *chunkstore.ClientOutput) { old.Abandon(ctx, o) })
	}
	for len(g.parked) > 0 {
		h := g.parked[len(g.parked)-1]
		g.parked = g.parked[:len(g.parked)-1]
		g.send(ctx, h, false)
	}
}

// SetTable hands the chunk client placement table t, or the table delta makes of the one held. A
// delta it cannot apply, past a gap or failing its check, makes it want the whole table.
func (g *Mount) SetTable(ctx *core.Context, t *chunkstore.Table, delta *chunkstore.Delta, out *MountOutput) {
	g.out = out
	switch {
	case t != nil && t.Epoch > g.table.Epoch:
		g.table = *t
	case delta != nil && delta.Epoch > g.table.Epoch:
		next, err := g.table.Apply(delta)
		if err != nil {
			g.fetch = max(g.fetch, delta.Epoch)
			return
		}
		g.table = next
	default:
		return
	}
	if g.cl != nil {
		t := g.table
		g.chunked(ctx, func(o *chunkstore.ClientOutput) { g.cl.SetTable(ctx, t, o) })
	}
}

// SetMembership takes the disks' loops and, when not nil, the shard map's groups. The router
// learns only the voters whose disk has a loop: a voter's node the control plane has not heard within
// node_down_after has none, and a send there waits on a dead node or its loop 0, which has no replica.
func (g *Mount) SetMembership(ctx *core.Context, plans []meta.Group, disks []meta.DiskAddr, out *MountOutput) {
	g.out = out
	if disks != nil {
		g.disks = slices.Clone(disks)
		g.setAddrs()
	}
	if plans == nil {
		return
	}
	smap := meta.ShardMap{Groups: slices.Clone(plans)}
	if smap.CheckRanges() != nil || len(smap.Groups) < 2 {
		return
	}
	reach := meta.ShardMap{Groups: slices.Clone(smap.Groups)}
	for k := 1; k < len(reach.Groups); k++ {
		gr := &reach.Groups[k]
		gr.Voters = slices.DeleteFunc(slices.Clone(gr.Voters), func(v meta.Replica) bool {
			i := slices.IndexFunc(g.disks, func(a meta.DiskAddr) bool { return a.Disk == v.Disk })
			if i < 0 || g.disks[i].At.Loop == 0 {
				return true
			}
			g.mc.SetLoop(v.Node, gr.ID, g.disks[i].At.Loop)
			return false
		})
	}
	g.routed(ctx, func(o *meta.RouterOutput) {
		if err := g.mc.SetShardMap(ctx, &reach, o); err != nil {
			panic(fmt.Sprintf("fsclient: shard map: %v", err))
		}
	})
	g.smap, g.mapped = smap, true
	if g.m != nil {
		g.m.gen = smap.Generation()
	}
	g.askVolume(ctx)
}

func (g *Mount) setAddrs() {
	if g.cl == nil {
		return
	}
	for _, a := range g.disks {
		g.cl.SetAddr(a.Disk, a.At)
	}
}

// OnEvent takes a meta answer, a new owner's ask to re-register, an owner's drain, a chunk reply, its poll timer, either client's
// timer or a lost peer. The caller reads the kernel's queue dry before a meta answer: the mount
// writes no attributes fetched before a request for the same inode that it has read, and one the
// kernel queued before the reply would be sent before it lands, so the kernel would drop its
// fresh answer for the older one (attr_version).
func (g *Mount) OnEvent(ctx *core.Context, ev *core.Event, out *MountOutput) {
	g.out = out
	_, kind, _, _ := meta.Peek(&ev.Msg)
	switch {
	case ev.Kind == core.EvNetRecv && ev.Msg.Group() && kind == meta.KindReclaim:
		group, session, term, err := meta.DecodeReclaim(ctx.Pool, &ev.Msg)
		if ev.Msg.Buf != core.NoBuf {
			ctx.Pool.Free(ev.Msg.Buf)
		}
		if err == nil {
			g.routed(ctx, func(o *meta.RouterOutput) { g.mc.Led(ctx, group, term, ev.Peer.Node, o) })
		}
		if err == nil && session == g.session && g.mapped && (!g.unsettled || g.plant.noIncFence) {
			g.reclaim(ctx, group, term)
		}
	case ev.Kind == core.EvNetRecv && ev.Msg.Group() && kind == meta.KindDrain:
		_, session, ask, err := meta.DecodeDrain(ctx.Pool, &ev.Msg)
		if ev.Msg.Buf != core.NoBuf {
			ctx.Pool.Free(ev.Msg.Buf)
		}
		if err == nil && session == g.session && ask.Volume == g.cfg.Volume && g.mapped && (!g.unsettled || g.plant.noIncFence) {
			g.feed(ctx, func(o *Output) { g.m.Drain(ctx, &ask, o) })
		}
	case ev.Kind == core.EvTimer && ev.Timer == PollTimer:
		polls := g.polls
		g.polls = nil
		for _, h := range polls {
			if h.due > ctx.Now {
				if len(g.polls) == 0 || h.due < g.pollAt {
					g.pollAt = h.due
				}
				g.polls = append(g.polls, h)
				continue
			}
			g.send(ctx, h, false)
		}
		if len(g.polls) > 0 {
			g.out.Actions = append(g.out.Actions, core.Action{Kind: core.ActSetTimer, Timer: PollTimer, At: g.pollAt})
		}
	case ev.Kind == core.EvNetRecv && ev.Msg.Group(), ev.Kind == core.EvTimer && ev.Timer == MountTimer:
		g.routed(ctx, func(o *meta.RouterOutput) { g.mc.OnEvent(ctx, ev, o) })
	case ev.Kind == core.EvNetRecv && g.cl != nil, ev.Kind == core.EvTimer && ev.Timer == chunkstore.ClientTimer && g.cl != nil:
		g.chunked(ctx, func(o *chunkstore.ClientOutput) { g.cl.OnEvent(ctx, ev, o) })
	case ev.Kind == core.EvNetRecv && ev.Msg.Buf != core.NoBuf:
		ctx.Pool.Free(ev.Msg.Buf)
	case ev.Kind == core.EvPeerLost:
		g.routed(ctx, func(o *meta.RouterOutput) { g.mc.OnEvent(ctx, ev, o) })
		if g.cl != nil {
			g.chunked(ctx, func(o *chunkstore.ClientOutput) { g.cl.OnEvent(ctx, ev, o) })
		}
	}
}

// Request serves one request frame read from the device at wall-clock time now, in nanoseconds:
// INIT here, a frame that does not decode with ENOSYS for an unknown opcode and EIO otherwise, and
// every other request through the machine. An INIT of another major version is answered EPROTO
// and returns why, since the mount cannot go on.
func (g *Mount) Request(ctx *core.Context, now int64, frame []byte, out *MountOutput) error {
	g.out = out
	err := fuseproto.Decode(frame, &g.rq)
	switch {
	case err != nil && len(frame) >= 16:
		errno := fuseproto.EIO
		if errors.Is(err, fuseproto.ErrOpcode) {
			errno = fuseproto.ENOSYS
		}
		out.Replies = fuseproto.AppendError(out.Replies, binary.LittleEndian.Uint64(frame[8:]), errno)
	case err != nil:
	case g.rq.Opcode != fuseproto.OpInit && (ctx.Now >= g.until || g.cfg.Pool == 0):
		if g.resumed != 0 && g.session == 0 {
			g.queued = max(g.queued, g.rq.Unique&^fuseproto.UniqueResend)
		}
		if n := len(g.waiting); n < cap(g.waiting) {
			g.waiting = g.waiting[:n+1]
		} else {
			g.waiting = append(g.waiting, waitingFrame{})
		}
		w := &g.waiting[len(g.waiting)-1]
		w.now, w.frame = now, append(w.frame[:0], frame...)
	case g.rq.Opcode == fuseproto.OpInit:
		o, err := Negotiate(&g.rq.Init)
		if err != nil {
			out.Replies = fuseproto.AppendError(out.Replies, g.rq.Unique, EPROTO)
			return fmt.Errorf("fsclient: %w: %d.%d", err, g.rq.Init.Major, g.rq.Init.Minor)
		}
		g.params, g.inited = fuseproto.Params{Kernel: g.rq.Init, Daemon: o}, true
		out.Replies = fuseproto.AppendInit(out.Replies, g.rq.Unique, &o)
	default:
		g.feed(ctx, func(o *Output) { g.m.Request(ctx, now, &g.rq, o) })
	}
	return nil
}

// Flush hands the machine each of out's Openers' credentials as creds reads them, nil when it
// cannot, which may add more to out, calls state if Handles, Appends or the session changed since its
// last call, then writes each of out's Replies and Data frames with write, freeing the Data buffers: a
// successor adopting the mount after any reply knows every handle the kernel holds. After writing
// a drop of the kernel's attributes, or a suspend too short to owe one, it moves Sleep to the
// pass's clocks and calls state again (wake).
func (g *Mount) Flush(ctx *core.Context, out *MountOutput, creds func(Opener) *Creds, state func(), write func(frame []byte)) {
	g.out = out
	for i := 0; i < len(out.Openers); i++ {
		token, c := out.Openers[i].Token, creds(out.Openers[i])
		g.feed(ctx, func(o *Output) { g.m.OpenerDone(ctx, token, c, o) })
	}
	changed := g.m != nil && (g.m.unsavedAppend() || g.m.changed)
	if changed && !g.plant.stateAfterReplies {
		g.m.changed = false
		state()
	}
	g.roll(ctx.Now)
	for b := out.Replies; len(b) > 0; b = b[binary.LittleEndian.Uint32(b):] {
		if binary.LittleEndian.Uint64(b[8:]) != 0 {
			g.answered++
		}
		write(b[:binary.LittleEndian.Uint32(b)])
	}
	g.answered += uint64(len(out.Data))
	for _, buf := range out.Data {
		b := ctx.Pool.Bytes(buf)
		write(b[:binary.LittleEndian.Uint32(b)])
		ctx.Pool.Free(buf)
	}
	g.forgetAppends()
	woke := g.wake(ctx)
	if changed && g.plant.stateAfterReplies || woke {
		g.m.changed = false
		state()
	}
	g.forgetSent()
}

// feed runs f on the machine and makes the calls its output asks for, the chunk calls first, as
// their data aliases the request's frame or the machine's memory only until they are made.
func (g *Mount) feed(ctx *core.Context, f func(o *Output)) {
	o := g.outs.get()
	defer g.outs.put()
	o.Reset()
	g.m.left = remaining(g.until, ctx.Now)
	g.m.cfg.Exported = g.params.Daemon.Flags&fuseproto.FlagExportSupport != 0
	f(o)
	g.raiseFloor(g.m.floor)
	for i := range o.Chunks {
		g.chunk(ctx, &o.Chunks[i])
	}
	for _, s := range o.Txns {
		g.txn(ctx, s)
	}
	g.out.Replies = append(g.out.Replies, o.Replies...)
	g.out.Data = append(g.out.Data, o.Data...)
	for _, rd := range o.Reads {
		g.read(ctx, rd)
	}
	g.out.Openers = append(g.out.Openers, o.Openers...)
}

// chunk makes one chunk-client call. A flush the client refuses for want of pool waits to be sent
// again, as a shortage of this node's memory loses no acknowledged write; any other call it cannot
// take, or made while take has no client in place, completes each chunk it covers with an error,
// which the machine answers EIO.
func (g *Mount) chunk(ctx *core.Context, c *ChunkCall) {
	var err error
	if !c.Read && ctx.Now >= g.until && !g.plant.writeLapsed {
		if n := len(g.writes); n < cap(g.writes) {
			g.writes = g.writes[:n+1]
		} else {
			g.writes = append(g.writes, heldWrite{})
		}
		w := &g.writes[len(g.writes)-1]
		w.c, w.data = *c, append(w.data[:0], c.Data...)
		w.c.Data = w.data
		return
	}
	if g.cl == nil {
		g.failed(ctx, c)
		return
	}
	g.chunked(ctx, func(o *chunkstore.ClientOutput) {
		switch {
		case c.Read:
			err = g.cl.Read(ctx, c.Token, c.File, c.Off, c.N, o)
		case c.Punch != 0:
			err = g.cl.PunchAt(ctx, c.Token, c.File, c.Off, c.Punch, c.At, o)
		default:
			err = g.cl.Write(ctx, c.Token, c.File, c.Off, c.Data, c.Granted, o)
		}
	})
	if err != nil && c.Granted && errors.Is(err, core.ErrPoolExhausted) && !g.plant.flushDropped {
		g.refused = append(g.refused, *c)
		return
	}
	if err != nil && !g.plant.dropRefused {
		g.failed(ctx, c)
	}
}

// failed completes each chunk c covers with an error, which the machine answers EIO.
func (g *Mount) failed(ctx *core.Context, c *ChunkCall) {
	for off, n := c.Off, c.len(); off < c.Off+n; off = (off/core.ChunkSize + 1) * core.ChunkSize {
		done := chunkstore.Completion{Token: c.Token, Off: off, Status: chunkstore.StatusMissing, Buf: core.NoBuf}
		g.feed(ctx, func(o *Output) { g.m.ChunkDone(ctx, &done, o) })
	}
}

// chunked runs f on the chunk client and hands each completion to the machine.
func (g *Mount) chunked(ctx *core.Context, f func(o *chunkstore.ClientOutput)) {
	o := g.couts.get()
	defer g.couts.put()
	o.Reset()
	f(o)
	g.out.Actions = append(g.out.Actions, o.Actions...)
	g.fetch = max(g.fetch, o.Fetch)
	for i := range o.Done {
		g.feed(ctx, func(out *Output) { g.m.ChunkDone(ctx, &o.Done[i], out) })
	}
}

// txn sends a Txn, recording its token before the router's answers are handed out, since the
// router may answer it inline. A Txn the router refuses is a broken invariant: the mount routes
// only by a map it checked, and a refusal handed back would be built and refused again forever.
func (g *Mount) txn(ctx *core.Context, s TxnSend) {
	if ctx.Now >= g.until {
		g.held = append(g.held, s)
		return
	}
	s.Txn.From = meta.Sender{Mount: true, Session: g.session, Inc: g.start(g.session), Floor: g.txnFloor()}
	g.routed(ctx, func(o *meta.RouterOutput) {
		tok, err := g.mc.Txn(ctx, s.Txn, o)
		if err != nil {
			panic(fmt.Sprintf("fsclient: the router refused a Txn: %v", err))
		}
		g.txns[tok] = sentTxn{s.Token, g.session}
	})
}

// read sends a Read under a copy the mount keeps until its answer.
func (g *Mount) read(ctx *core.Context, rd Read) {
	var h *sentRead
	if n := len(g.free); n > 0 {
		h, g.free = g.free[n-1], g.free[:n-1]
	} else {
		h = new(sentRead)
	}
	h.token, h.group, h.record = rd.Token, 0, false
	h.rd = meta.Read{Start: append(h.rd.Start[:0], rd.Start...), End: append(h.rd.End[:0], rd.End...), Limit: rd.Limit, Reg: rd.Reg, Session: rd.Session, Mount: rd.Mount, Term: rd.Term, Drain: rd.Drain, Mark: rd.Mark, Chunk: rd.Chunk}
	if rd.End == nil {
		h.rd.End = nil
	}
	if rd.Reg == meta.RegRelease && slices.ContainsFunc(g.reclaims, func(r reclaim) bool { return r.busy && bytes.Equal(r.reopen, rd.Start) }) {
		g.parked = append(g.parked, h)
		return
	}
	if rd.Poll {
		h.due = ctx.Now + cmp.Or(rd.After, PurgePoll)
		g.polls = append(g.polls, h)
		if len(g.polls) == 1 || h.due < g.pollAt {
			g.pollAt = h.due
			g.out.Actions = append(g.out.Actions, core.Action{Kind: core.ActSetTimer, Timer: PollTimer, At: h.due})
		}
		return
	}
	g.send(ctx, h, false)
}

// send sends h's Read, after the router's election wait when later.
func (g *Mount) send(ctx *core.Context, h *sentRead, later bool) {
	h.rd.Floor, h.rd.Inc = g.txnFloor(), g.start(h.rd.Session)
	g.routed(ctx, func(o *meta.RouterOutput) {
		var tok uint64
		var err error
		if later {
			tok, err = g.mc.ReadLater(ctx, &h.rd, o)
		} else {
			tok, err = g.mc.Read(ctx, &h.rd, o)
		}
		if err != nil {
			panic(fmt.Sprintf("fsclient: the router refused a Read: %v", err))
		}
		g.reads[tok] = h
	})
}

// reclaim takes owner term's ask that the mount re-register its opens of group, starting the
// re-registration unless one is in flight.
func (g *Mount) reclaim(ctx *core.Context, group, term uint64) {
	i := slices.IndexFunc(g.reclaims, func(r reclaim) bool { return r.group == group })
	if i < 0 {
		i = len(g.reclaims)
		g.reclaims = append(g.reclaims, reclaim{group: group})
	}
	r := &g.reclaims[i]
	r.term, r.asked = max(r.term, term), true
	if !r.busy {
		g.restart(ctx, r)
	}
}

// restart starts r over for its newest term, from the inodes the mount has open in its group.
func (g *Mount) restart(ctx *core.Context, r *reclaim) {
	r.asked, r.at = false, r.term
	r.inos = slices.DeleteFunc(g.m.Reclaim(r.inos[:0]), func(ino uint64) bool {
		g.key = g.m.key(g.key[:0], ino, meta.InodeAttr, nil)
		g.end = append(append(g.end[:0], g.key...), 0)
		id, err := g.smap.RouteScan(g.key, g.end)
		return err != nil || id != r.group || g.plant.noReclaim
	})
	g.step(ctx, r)
}

// step sends r's next step: the re-registration of an inode, or the end of them under r's term,
// to the start of r's group.
func (g *Mount) step(ctx *core.Context, r *reclaim) {
	rd := meta.Read{Limit: 1, Session: g.session, Mount: g.cfg.Mount}
	for n := len(r.inos); n > 0 && !slices.Contains(g.m.held, r.inos[n-1]); n-- {
		r.inos = r.inos[:n-1]
	}
	r.reopen = r.reopen[:0]
	if n := len(r.inos); n > 0 {
		g.key = g.m.key(g.key[:0], r.inos[n-1], meta.InodeAttr, nil)
		r.inos = r.inos[:n-1]
		rd.Reg = meta.RegReopen
		r.reopen = append(r.reopen, g.key...)
	} else if k := slices.IndexFunc(g.smap.Groups, func(gr meta.Group) bool { return gr.ID == r.group }); k >= 0 {
		g.key = append(g.key[:0], g.smap.Groups[k].Start...)
		rd.Reg, rd.Term = meta.RegReclaimed, r.at
	} else {
		g.drop(r)
		return
	}
	g.end = append(append(g.end[:0], g.key...), 0)
	rd.Start, rd.End = g.key, g.end
	var h *sentRead
	if n := len(g.free); n > 0 {
		h, g.free = g.free[n-1], g.free[:n-1]
	} else {
		h = new(sentRead)
	}
	h.token, h.group = 0, r.group
	h.rd = meta.Read{Start: append(h.rd.Start[:0], rd.Start...), End: append(h.rd.End[:0], rd.End...), Limit: rd.Limit, Reg: rd.Reg, Session: rd.Session, Mount: rd.Mount, Term: rd.Term, Drain: rd.Drain, Mark: rd.Mark}
	r.busy = true
	g.send(ctx, h, false)
}

// reclaimed takes the answer to a step of group's re-registration: one that failed for good ends
// it, as for a fenced session, which has no opens to re-register; otherwise the next step follows,
// or after the end the re-registration starts over if asked again meanwhile.
func (g *Mount) reclaimed(ctx *core.Context, group uint64, reg byte, err error) {
	i := slices.IndexFunc(g.reclaims, func(r reclaim) bool { return r.group == group })
	if i < 0 {
		return
	}
	r := &g.reclaims[i]
	r.busy = false
	g.unpark(ctx, r.reopen)
	switch {
	case err != nil:
		g.drop(r)
	case reg == meta.RegReopen:
		g.step(ctx, r)
	case r.asked:
		g.restart(ctx, r)
	default:
		g.drop(r)
	}
}

// unpark sends the releases held behind the re-registration of key.
func (g *Mount) unpark(ctx *core.Context, key []byte) {
	if len(key) == 0 {
		return
	}
	for i := 0; i < len(g.parked); {
		h := g.parked[i]
		if !bytes.Equal(h.rd.Start, key) {
			i++
			continue
		}
		g.parked = slices.Delete(g.parked, i, i+1)
		g.send(ctx, h, false)
	}
}

func (g *Mount) drop(r *reclaim) {
	g.reclaims = slices.DeleteFunc(g.reclaims, func(q reclaim) bool { return q.group == r.group })
}

// lasting reports a Read error that asking again gets again.
func lasting(err error) bool {
	return errors.Is(err, meta.ErrMalformed) || errors.Is(err, meta.ErrTooLarge) || errors.Is(err, meta.ErrFenced)
}

// routed runs f on the meta client and hands each answer to the machine. A Read answered with an
// error that lasts fails; one answered any other error goes again after the router's election
// wait, as a halted group's replacement may answer it, and at once would spin on an error that lasts.
func (g *Mount) routed(ctx *core.Context, f func(o *meta.RouterOutput)) {
	o := g.routs.get()
	defer g.routs.put()
	o.Reset()
	f(o)
	g.out.Actions = append(g.out.Actions, o.Actions...)
	for i := range o.Reads {
		a := &o.Reads[i]
		h, ok := g.reads[a.Token]
		if !ok {
			continue
		}
		delete(g.reads, a.Token)
		if errors.Is(a.Err, meta.ErrFenced) && h.rd.Session == g.session {
			g.lose(ctx.Now)
		}
		if a.Err != nil && (!lasting(a.Err) || g.plant.retryLasting) {
			g.send(ctx, h, true)
			continue
		}
		if h.record {
			g.tookVolume(ctx, h, a)
			continue
		}
		tok := h.token
		g.free = append(g.free, h)
		if h.group != 0 {
			if h.rd.Session == g.session {
				g.reclaimed(ctx, h.group, h.rd.Reg, a.Err)
			}
			continue
		}
		if a.Err != nil && g.plant.lastingMissing {
			g.feed(ctx, func(out *Output) { g.m.ReadDone(ctx, tok, nil, out) })
			continue
		}
		if a.Err != nil {
			g.feed(ctx, func(out *Output) { g.m.ReadFailed(ctx, tok, out) })
			continue
		}
		g.feed(ctx, func(out *Output) { g.m.ReadDone(ctx, tok, a.KVs, out) })
	}
	for i := range o.Answers {
		a := &o.Answers[i]
		sent, ok := g.txns[a.Token]
		if !ok {
			continue
		}
		delete(g.txns, a.Token)
		if errors.Is(a.Err, meta.ErrFenced) && sent.session == g.session {
			g.lose(ctx.Now)
		}
		g.feed(ctx, func(out *Output) { g.m.TxnDone(ctx, sent.token, &a.Result, a.Err, out) })
	}
}
