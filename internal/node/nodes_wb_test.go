package node

import (
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// The write-back run: the purge run's cluster, its filesystem group holding volume 1 in pool 1
// with wbFiles empty files, and a FUSE mount of the volume that node 4 serves on its loop 0
// beside its node, its process's wiring node.Process as a node started with a mount runs it: the
// mount buffers its processes' writes under node 4's space grants, which the node's session
// heartbeats ask the control-plane leader for, and the devices refuse what is written through
// past write_limit. wbProcs processes write the files whole, each writer growing its file until
// the disks pass write_limit, fsync and read them, first until node 4 holds a grant, since a new
// leader grants nothing until its fills are fresh and a pool copying grows no grant, so faults
// from the start leave most runs no grant to buffer under; then while faults run: the leader or another voter
// crashed, storage node 5 or 6 crashed, a link between a voter and a storage node cut, and node
// 4's session evicted, so it starts a new one, whose grant starts at none. Then the faults stop
// and the processes go on reading, writing what they still owe, for wbQuiet: long enough for a
// session evicted again under a leader elected as the faults stop, which waits dead_wait from that
// leader's start, to be fenced and the mount to start a new one. Last, every file is read back
// whole past the page cache (readBack).
const (
	wbFiles     = 4
	wbProcs     = 4
	wbWriteBack = 32 << 20

	invWbLost     = "a read in a handle opened after a clean close sees the bytes that close covers"
	invWbGranted  = "no granted flush is refused for space"
	invWbAnswered = "no flush goes granted under a session before an answer gave that session a grant"
	invWbBudget   = "node 4 buffers no write past the grant the leader's last answer taken gave it, none for an answer to a heartbeat older than its last MaxUnanswered, nor once flushes since that answer's heartbeat and what is buffered reach (1+ReuseBudget) grants"
	invWbErrno    = "every system call succeeds, but a write fails ENOSPC while a device refuses a write through for space, and an fsync or close fails after a flush of its file failed or its node took a new session since its handle opened or last failed"
	invWbKernel   = "the kernel takes every reply"
	invWbLacks    = "each primary's facts count a member lacking chunk copies at its place exactly where short has its bit, adding up to lacking, and each recovery read out names another disk"
	invWbHeld     = "once the quiet time's give-ups are made, some disk holds whole each chunk's newest acknowledged version or a later one"
)

// wbDisk gives the run's 256 MiB disks a log reserve that leaves the grants room above write_limit,
// and a write_limit its writers pass within the run.
var wbDisk = runDisk{writeLimit: 15, replay: 4 << 20}

var (
	wbGrantWithin = 15 * Interval
	wbFaultFor    = 20 * Interval
	wbQuiet       = meta.DeadWait + 10*Interval
)

type wbRun struct {
	*purgeRun
	sr      *storeRep
	g       *fsclient.Mount
	out     fsclient.MountOutput
	kern    *sim.Mount
	hist    *sim.History
	frames  [][]byte
	procs   []*wbProc
	sizes   [wbFiles]int64
	writers [wbFiles]*wbProc
	ids     uint64
	// mounted is set once the mount is ready, started once the files exist, quiet once the faults
	// stop, after which no writer grows its file, draining once the quiet time ends, after which each
	// process closes its file and opens none, and readingBack once all are closed (readBack).
	mounted, started, quiet, draining, readingBack bool
	// gaveUp counts the give-ups the quiet time made, giveUpAt when it next looks for one; backNext
	// is the next file the read-back reads, backBytes the bytes it read.
	gaveUp, giveUpAt, backNext, backBytes int
	upd                                   chunkstore.Update
	rp                                    chunkstore.Response
	// granted is the inode of each granted chunk write sent and not yet answered, by ID; failedAt when each inode's flushes failed; taken node 4's session
	// and takenAt when it took each; sentBeats each heartbeat node 4 sent in its session, by
	// request, and grantedUnder the sessions an answer to one of their heartbeats granted space.
	granted  map[core.RequestID]uint64
	failedAt map[uint64][]core.Tick
	// writing is the chunk of each chunk write sent and not yet answered OK, by ID, and acked each
	// version a write was answered OK with.
	writing      map[core.RequestID]core.ChunkID
	acked        map[chunkstore.ChunkVersion]bool
	taken        uint64
	takenAt      []core.Tick
	sentBeats    map[uint64]wbBeat
	grantedUnder map[uint64]bool
	beat         meta.SessionBeat
	answer       meta.SessionAnswer
	// grant is pool 1's grant from the last answer node 4 took, as GrantClient.Answer takes one
	// (the newest request from an issuer not older, and none for a heartbeat older than the last
	// MaxUnanswered reporting pool 1), base the flush count its heartbeat reported, charged node 4's
	// flushed and buffered blocks at the last check of invWbBudget, and poolBeats the heartbeats
	// reporting pool 1 sent in the session.
	grant, base, charged, answeredReq, beatSession uint64
	poolBeats                                      int
	issuer                                         meta.Issuer
	// cut is the reads that returned less than they asked, with no error, when a page past those
	// bytes may have failed EIO (cutShort): the kernel returns what it copied first.
	cut []int
	// noSpaceAt is when a device refused a write sent through for space.
	noSpaceAt []core.Tick
	// wasDue is whether a heartbeat was due early after node 4's last pass.
	wasDue                                                               bool
	grantErr, answerErr, budgetErr, errnoErr, kernErr, lacksErr, heldErr error
	// lacksAt is when lacks next reads the primaries' facts, into members.
	lacksAt core.Tick
	members []ops.Member
	wbCounts
	wbResume
	// dropAnswer plants a lost answer (sim.Calls.Drop).
	dropAnswer int
	// hangBack plants a read-back whose reads hang once it read so many bytes: hangKernel loses the kernel's requests,
	// else the mount's reads of chunks are lost.
	hangBack   int
	hangKernel bool
	hungAt     core.Tick
}

// wbBeat is a heartbeat of node 4: its session, and whether it reported pool 1, that pool's
// flush count and which of the session's heartbeats reporting it it was.
type wbBeat struct {
	session, flushed uint64
	pool             bool
	nth              int
}

// wbCounts is what a write-back run saw: flushes sent granted, writes sent through and of them
// while the observed grant's budget was used up, answers that gave a used-up budget back, grants that shrank,
// heartbeats and of them those sent early, sessions taken after the first, writes refused
// ENOSPC past write_limit, and reads of a primary's facts counting a member lacking two chunk copies or more
// and naming a recovery read out.
type wbCounts struct {
	flushes, throughs, spentThroughs, refills, shrinks, beats, early, newSessions, enospc, lagged, reading int
}

func (c *wbCounts) add(o wbCounts) {
	c.flushes, c.throughs, c.spentThroughs, c.refills = c.flushes+o.flushes, c.throughs+o.throughs, c.spentThroughs+o.spentThroughs, c.refills+o.refills
	c.shrinks, c.beats, c.early, c.newSessions, c.enospc = c.shrinks+o.shrinks, c.beats+o.beats, c.early+o.early, c.newSessions+o.newSessions, c.enospc+o.enospc
	c.lagged, c.reading = c.lagged+o.lagged, c.reading+o.reading
}

func newWbRun(t testing.TB, seed uint64) *wbRun {
	w := &wbRun{purgeRun: newPurgeRunOf(t, seed, purgePlants{}, wbDisk), granted: map[core.RequestID]uint64{}, writing: map[core.RequestID]core.ChunkID{}, acked: map[chunkstore.ChunkVersion]bool{}, failedAt: map[uint64][]core.Tick{}, grantedUnder: map[uint64]bool{}, sentBeats: map[uint64]wbBeat{}}
	w.sr = w.ns[0]
	w.sr.wb = w
	w.sr.nl.Mount, w.sr.nl.WriteBack = w, wbWriteBack
	w.hist = sim.NewHistory(w.s, 1<<14)
	n := w.s.Node(w.sr.id)
	w.g = fsclient.NewMount(fsclient.Config{Volume: 1, Mount: 1, SlotLimit: 1 << 20}, 1)
	w.kern = sim.NewMount(func() core.Tick { return n.Clock().Read(w.s.Time()).Mono }, w.hist)
	l0 := core.NodeID{Node: w.sr.id}
	n.AddActor(l0, (*wbServer)(w))
	for i := range wbProcs + 1 {
		pr := &wbProc{w: w, p: w.kern.Process(uint32(i)), client: uint32(i), op: -1, reader: i == wbProcs}
		w.procs = append(w.procs, pr)
		n.AddActor(l0, pr)
	}
	w.inv.Register(invWbLost, func() error {
		ops := slices.Clone(w.hist.Ops())
		for _, i := range w.cut {
			ops[i].Input[2] = ops[i].Output[1]
		}
		if b, bad := sim.CloseToOpen(ops, nil); bad {
			return fmt.Errorf("read %+v", ops[b.Read])
		}
		return nil
	})
	w.inv.Record(invWbGranted, &w.grantErr)
	w.inv.Record(invWbAnswered, &w.answerErr)
	w.inv.Record(invWbBudget, &w.budgetErr)
	w.inv.Record(invWbErrno, &w.errnoErr)
	w.inv.Record(invWbKernel, &w.kernErr)
	w.inv.Record(invWbLacks, &w.lacksErr)
	w.inv.Record(invWbHeld, &w.heldErr)
	w.inv.Record(invWbNewBeat, &w.newBeatErr)
	w.planted = w.lacks
	return w
}

// lacks checks invWbLacks every 5 ms over each storage disk's facts of the PGs it leads.
func (w *wbRun) lacks() {
	if w.s.Time() < w.lacksAt || w.lacksErr != nil {
		return
	}
	w.lacksAt = w.s.Time() + 5_000
	for _, sr := range w.ns {
		n := w.s.Node(sr.id)
		if !n.Up() || n.Paused() {
			continue
		}
		ctx := n.Context()
		for _, dm := range sr.dms {
			if dm.dl.D == nil || dm.dl.D.rep == nil {
				continue
			}
			w.members = members(&ctx, dm.dl.D.rep, &dm.dl.D.reads, w.members[:0], func(core.PGID) bool { return true })
			for _, m := range w.members {
				var sum, most uint32
				var short uint8
				for p, c := range m.Lacks {
					sum, most = sum+c, max(most, c)
					if c > 0 {
						short |= 1 << p
					}
				}
				if most > 1 {
					w.lagged++
				}
				for _, rr := range m.RecoveryReads {
					if rr.Disk == m.Disk || rr.Reads == 0 {
						w.lacksErr = fmt.Errorf("at %d disk %d's primary of PG %d.%d gives recovery reads %+v", w.s.Time(), m.Disk, m.Pool, m.PG, m.RecoveryReads)
					}
					w.reading++
				}
				if m.Role == "primary" && (short != m.Short || sum != m.Lacking) {
					w.lacksErr = fmt.Errorf("at %d disk %d's primary of PG %d.%d gives short %b lacking %d, by place %v", w.s.Time(), m.Disk, m.Pool, m.PG, m.Short, m.Lacking, m.Lacks)
				}
			}
		}
	}
}

// detachPool is node 4's pool as the mount frees from it: a buffer a send in the network still
// names is copied into that send first.
type detachPool struct {
	core.BufPool
	s    *sim.Scheduler
	node uint32
}

func (p detachPool) Free(b core.IOBuf) {
	p.s.Detach(p.node, b)
	p.BufPool.Free(b)
}

func (w *wbRun) ctx(ctx *core.Context) *core.Context {
	c := *ctx
	c.Pool = detachPool{ctx.Pool, w.s, w.sr.id}
	return &c
}

func (w *wbRun) SetGrants(g *meta.GrantClient, writeBack int) { w.g.SetGrants(g, writeBack) }
func (w *wbRun) SetSessions(t *chunkstore.SessionTable)       { w.g.SetSessions(t) }
func (w *wbRun) Settled()                                     { w.g.Settled() }
func (w *wbRun) Fenced() uint64                               { return w.g.Fenced() }
func (w *wbRun) SetPools(pools []meta.PoolGrant)              { w.g.SetPools(pools) }
func (w *wbRun) WantsTable() bool                             { return w.g.WantsTable() }
func (w *wbRun) Ready() bool                                  { return w.g.Ready() }

// Quit starts nothing: the run stops no process gracefully.
func (w *wbRun) Quit(_ *core.Context, acts []core.Action) []core.Action { return acts }
func (w *wbRun) Detached() bool                                         { return false }
func (w *wbRun) Owing(dst []uint64) []uint64                            { return dst }

func (w *wbRun) Initialized() bool {
	_, ok := w.g.Params()
	return ok
}

func (w *wbRun) Owns(t core.TimerID) bool {
	return t == fsclient.MountTimer || t == fsclient.PollTimer || t == chunkstore.ClientTimer || t == wbReadyTimer
}

func (w *wbRun) SetSession(ctx *core.Context, id uint64, left core.Tick, acts []core.Action) []core.Action {
	w.handed(left)
	c := w.ctx(ctx)
	w.out.Reset()
	w.g.SetSession(c, id, left, &w.out)
	return w.flush(c, acts)
}

// Resumed ends the mount's lease, serves every request the kernel queued and hands the mount the
// resume, as fuse.Daemon.Resumed does.
func (w *wbRun) Resumed(ctx *core.Context, acts []core.Action) []core.Action {
	acts = w.SetSession(ctx, 0, 0, acts)
	c := w.ctx(ctx)
	acts = w.serve(c, acts, -1)
	w.out.Reset()
	w.g.Resumed(&w.out)
	return w.flush(c, acts)
}

func (w *wbRun) SetTable(ctx *core.Context, t *chunkstore.Table, delta *chunkstore.Delta, acts []core.Action) []core.Action {
	c := w.ctx(ctx)
	w.out.Reset()
	w.g.SetTable(c, t, delta, &w.out)
	return w.flush(c, acts)
}

func (w *wbRun) SetMembership(ctx *core.Context, plans []meta.Group, disks []meta.DiskAddr, acts []core.Action) []core.Action {
	c := w.ctx(ctx)
	w.out.Reset()
	w.g.SetMembership(c, plans, disks, &w.out)
	return w.flush(c, acts)
}

// done does node 4's steps, attaching the mount, and notes its grants and heartbeats.
func (w *wbRun) done(ctx *core.Context) {
	p := &w.sr.nl
	for _, s := range p.Steps {
		if s == StepAttach {
			w.mounted = true
		}
	}
	p.Steps = p.Steps[:0]
	w.observe(ctx, &p.Out)
	w.drain()
}

// observe notes node 4's session and the heartbeats it sends: one in a new session holds no grant.
func (w *wbRun) observe(ctx *core.Context, out *Output) {
	n := w.sr.nl.N
	if id, _ := n.Session(ctx); id != w.taken {
		if w.taken != 0 {
			w.newSessions++
		}
		w.taken = id
		w.takenAt = append(w.takenAt, w.s.Time())
		w.locker.leftLock(w.s.Time())
	}
	for i := range out.Actions {
		if a := &out.Actions[i]; a.Kind == core.ActNetSend && a.Msg.Group() {
			if _, kind, _, ok := meta.Peek(&a.Msg); ok && kind == meta.KindSessionBeat && meta.DecodeSessionBeat(ctx.Pool, &a.Msg, &w.beat) == nil {
				if w.beat.Session != w.beatSession {
					w.firstBeat()
					w.beatSession, w.grant, w.poolBeats = w.beat.Session, 0, 0
					clear(w.sentBeats)
				}
				b := wbBeat{session: w.beat.Session}
				if i := slices.IndexFunc(w.beat.Pools, func(p meta.PoolBeat) bool { return p.Pool == runPool }); i >= 0 {
					w.poolBeats++
					b.flushed, b.pool, b.nth = w.beat.Pools[i].Flushed, true, w.poolBeats
				}
				w.sentBeats[w.beat.Request] = b
				w.lastBeat = max(w.lastBeat, w.beat.Request)
				w.beats++
				if w.wasDue {
					w.early++
				}
			}
		}
	}
	w.wasDue = n.Grants().Due()
}

// answered takes an answer to node 4's heartbeat, before node 4 takes it: pool 1's grant and the
// flush count its budget counts from, and whether it granted the heartbeat's session space.
func (w *wbRun) answered(ctx *core.Context, ev *core.Event) {
	if ev.Kind != core.EvNetRecv || !ev.Msg.Group() {
		return
	}
	if _, kind, _, ok := meta.Peek(&ev.Msg); !ok || kind != meta.KindRenewed {
		return
	}
	a := &w.answer
	if _, err := meta.DecodeRenewed(ctx.Pool, &ev.Msg, a); err != nil {
		return
	}
	grant := uint64(0)
	if i := slices.IndexFunc(a.Grants, func(g meta.PoolGrant) bool { return g.Pool == runPool }); i >= 0 && a.Status != meta.SessionFenced {
		grant = a.Grants[i].Grant
	}
	b, ok := w.sentBeats[a.Request]
	if a.Status == meta.SessionRenewed && grant > 0 {
		w.grantedUnder[b.session] = true
	}
	w.renewed(a)
	if a.Request <= w.answeredReq || cmp.Or(cmp.Compare(a.Issuer.Term, w.issuer.Term), cmp.Compare(a.Issuer.Start, w.issuer.Start)) < 0 {
		return
	}
	w.answeredReq, w.issuer = a.Request, a.Issuer
	if !ok || !b.pool || w.poolBeats-b.nth >= meta.MaxUnanswered {
		w.grant = 0
		return
	}
	if grant > 0 && grant < w.grant {
		w.shrinks++
	}
	_, buffered, flushed := w.sr.nl.N.Grants().Granted(runPool)
	used := w.used(buffered + flushed)
	w.grant, w.base = grant, b.flushed
	if used && !w.used(buffered+flushed) {
		w.refills++
	}
}

// used reports whether charged, node 4's flushed and buffered blocks, used up the budget of the
// grant observed.
func (w *wbRun) used(charged uint64) bool {
	return w.grant > 0 && charged-w.base >= (1+meta.ReuseBudget)*w.grant
}

// budget checks what node 4 buffered since the last check against the grant observed.
func (w *wbRun) budget() {
	_, buffered, flushed := w.sr.nl.N.Grants().Granted(runPool)
	c := buffered + flushed
	if c > w.charged && (buffered > w.grant || c-w.base > (1+meta.ReuseBudget)*w.grant) && w.budgetErr == nil {
		w.budgetErr = fmt.Errorf("at %d node 4 buffered %d blocks, %d buffered and %d flushed since the heartbeat of the grant of %d answered", w.s.Time(), c-w.charged, buffered, c-buffered-w.base, w.grant)
	}
	w.charged = c
}

// OnEvent hands the mount ev: for wbReadyTimer one request the kernel queued, else ev, serving
// every request the kernel queued first if ev is a meta answer, as fuse.Daemon.OnEvent does, and notes the devices' answers to its granted flushes.
func (w *wbRun) OnEvent(ctx *core.Context, ev *core.Event, acts []core.Action) ([]core.Action, error) {
	c := w.ctx(ctx)
	if ev.Kind == core.EvTimer && ev.Timer == wbReadyTimer {
		return w.serve(c, acts, 1), nil
	}
	if ev.Kind == core.EvNetRecv && ev.Msg.Group() {
		acts = w.serve(c, acts, -1)
	}
	w.replied(c, ev)
	w.out.Reset()
	w.g.OnEvent(c, ev, &w.out)
	acts = w.flush(c, acts)
	w.drain()
	return acts, nil
}

// serve hands the mount up to limit requests the kernel queued, all of them for a limit below 0.
func (w *wbRun) serve(c *core.Context, acts []core.Action, limit int) []core.Action {
	w.drain()
	for i := 0; i != limit && len(w.frames) > 0; i++ {
		fr := w.frames[0]
		w.frames = w.frames[1:]
		w.out.Reset()
		if err := w.g.Request(c, 1_700_000_000_000_000_000+int64(c.Now)*1000, fr, &w.out); err != nil {
			w.t.Fatal(err)
		}
		acts = w.flush(c, acts)
	}
	return acts
}

// drain reads what the kernel queued, once the mount is attached.
func (w *wbRun) drain() {
	if !w.mounted {
		return
	}
	for fr, ok := w.kern.Read(); ok; fr, ok = w.kern.Read() {
		if w.hangs() && w.hangKernel && binary.LittleEndian.Uint32(fr[4:]) == fuseRead {
			w.hungAt = cmp.Or(w.hungAt, w.s.Time())
			continue
		}
		w.frames = append(w.frames, fr)
	}
}

// flush has the mount write its replies to the kernel and make its actions, noting its chunk writes.
func (w *wbRun) flush(c *core.Context, acts []core.Action) []core.Action {
	w.g.Flush(c, &w.out, func(uint32) *fsclient.Creds { return &fsclient.Creds{} }, func() {}, w.reply)
	w.ungreet(c)
	w.budget()
	for i := range w.out.Actions {
		w.sent(c, &w.out.Actions[i])
	}
	if w.hangs() && !w.hangKernel {
		w.out.Actions = slices.DeleteFunc(w.out.Actions, func(a core.Action) bool {
			if a.Kind != core.ActNetSend || a.Msg.Group() {
				return false
			}
			frame, _ := chunkstore.Frame(c.Pool, &a.Msg)
			k, err := chunkstore.Peek(frame)
			lost := err == nil && k == chunkstore.KindRead
			if lost {
				w.hungAt = cmp.Or(w.hungAt, w.s.Time())
			}
			return lost
		})
	}
	return append(acts, w.out.Actions...)
}

func (w *wbRun) hangs() bool { return w.hangBack > 0 && w.readingBack && w.backBytes >= w.hangBack }

func (w *wbRun) reply(frame []byte) {
	if err := w.kern.Write(frame); err != nil && !errors.Is(err, sim.ErrNoInode) && w.kernErr == nil {
		w.kernErr = fmt.Errorf("at %d: %w", w.s.Time(), err)
	}
}

// sent notes a chunk write the mount sends: a granted flush, which must go under a session a
// grant was held under, or a write sent through.
func (w *wbRun) sent(c *core.Context, a *core.Action) {
	if a.Kind != core.ActNetSend || a.Msg.Group() {
		return
	}
	frame, data := chunkstore.Frame(c.Pool, &a.Msg)
	k, err := chunkstore.Peek(frame)
	if err != nil || k != chunkstore.KindWrite || chunkstore.DecodeUpdate(frame, data, &w.upd) != nil {
		return
	}
	w.writing[w.upd.ID] = w.upd.Chunk
	if !w.upd.Granted {
		w.throughs++
		if _, buffered, flushed := w.sr.nl.N.Grants().Granted(runPool); w.used(buffered + flushed) {
			w.spentThroughs++
		}
		return
	}
	w.flushes++
	w.granted[w.upd.ID] = uint64(w.upd.Chunk.Inode)
	if !w.grantedUnder[w.upd.Session] && w.answerErr == nil {
		w.answerErr = fmt.Errorf("at %d a flush of inode %d went granted under session %d, never granted", w.s.Time(), w.upd.Chunk.Inode, w.upd.Session)
	}
}

// replied notes a device's answer to a granted flush: refused for space breaks invWbGranted, and
// any other failure may fail the next fsync or close of each handle of its file.
func (w *wbRun) replied(c *core.Context, ev *core.Event) {
	if ev.Kind != core.EvNetRecv || ev.Msg.Group() {
		return
	}
	frame, data := chunkstore.Frame(c.Pool, &ev.Msg)
	if chunkstore.DecodeResponse(frame, data, &w.rp) != nil {
		return
	}
	if w.rp.Kind != chunkstore.KindReply {
		return
	}
	if c, ok := w.writing[w.rp.ID]; ok && w.rp.Status == chunkstore.StatusOK {
		w.acked[chunkstore.ChunkVersion{Chunk: c, Version: w.rp.Version}] = true
		delete(w.writing, w.rp.ID)
	}
	ino, ok := w.granted[w.rp.ID]
	if !ok {
		if w.rp.Status == chunkstore.StatusNoSpace {
			w.noSpaceAt = append(w.noSpaceAt, w.s.Time())
		}
		return
	}
	switch w.rp.Status {
	case chunkstore.StatusOK:
		delete(w.granted, w.rp.ID)
	case chunkstore.StatusNoSpace:
		if w.grantErr == nil {
			w.grantErr = fmt.Errorf("at %d device %+v refused granted flush %d of inode %d for space", w.s.Time(), ev.Peer, w.rp.ID, ino)
		}
		fallthrough
	default:
		w.failedAt[ino] = append(w.failedAt[ino], w.s.Time())
	}
}

// wbServer makes a pass of node 4's process for each request the kernel queued, with
// wbReadyTimer, as the loop's driver delivers fuse.ReadyTimer while the device holds requests.
type wbServer wbRun

// wbReadyTimer has the mount serve one request the kernel queued.
const wbReadyTimer core.TimerID = 0x77627264

func (s *wbServer) Ready() bool { return len(s.frames) > 0 }

func (s *wbServer) Next(ctx *core.Context, acts []core.Action) []core.Action {
	sr := s.sr
	sr.nl.Begin(ctx)
	return sr.nodeDone(ctx, sr.nl.OnEvent(ctx, &core.Event{Kind: core.EvTimer, Timer: wbReadyTimer}, acts))
}

// wbProc is a process of the mount: it opens a file and either, as the file's one writer, writes
// it whole and past its end in up to 128 KiB writes, or reads it, fsyncing or reading up to three
// times, then closes it, idle up to 2 ms between calls.
type wbProc struct {
	w      *wbRun
	p      *sim.Process
	client uint32
	// op is the index of its last call in the history, -1 before the first.
	op int
	// reader is the read-back's process, which makes no call before it (readBack).
	open, closing, reader bool
	writing               bool
	file                  int
	ino                   uint64
	id                    uint64
	written, size, backAt int64
	// back is where it is in the read-back (wbProc.readNext).
	left, back int
	wake       core.Tick
	// openAt is when it opened the file it holds, and reported when its last fsync or close
	// failed since.
	openAt, reported core.Tick
}

func (pr *wbProc) Ready() bool {
	return pr.w.started && pr.w.s.Time() >= pr.w.idleUntil && (!pr.reader || pr.w.readingBack) && pr.w.errnoErr == nil && !pr.p.Busy() && pr.w.s.Node(pr.w.sr.id).Context().Now >= pr.wake
}

func (pr *wbProc) Next(ctx *core.Context, acts []core.Action) []core.Action {
	h := pr.w.hist
	before := len(h.Ops())
	pr.next()
	if len(h.Ops()) > before {
		pr.op = before
	}
	pr.wake = ctx.Now + core.Tick(pr.w.rng.Below(2000))
	pr.w.drain()
	return acts
}

func (pr *wbProc) next() {
	w, p, rng := pr.w, pr.p, pr.w.rng
	if pr.op >= 0 && !pr.took(w.hist.Ops()[pr.op]) {
		return
	}
	if pr.reader || w.draining && !pr.owing() {
		pr.readNext()
		return
	}
	switch {
	case !pr.open:
		pr.file, pr.open, pr.left, pr.ino, pr.id, pr.openAt, pr.reported = int(rng.Below(wbFiles)), true, int(rng.Range(1, 4)), 0, 0, w.s.Time(), 0
		flags := uint32(0)
		if w.writers[pr.file] == nil && !w.quiet && rng.Chance(1, 2) {
			w.ids++
			w.writers[pr.file], pr.id, pr.written, flags = pr, w.ids, 0, 2
			pr.size = w.sizes[pr.file] + 8*int64(rng.Below(wbGrow/8))
		}
		p.Open(fmt.Sprintf("f%d", pr.file), flags)
	case pr.id != 0 && pr.written < pr.size && (pr.left == 0 || rng.Chance(7, 8)):
		n := min(pr.size-pr.written, 8*int64(rng.Range(1, 16<<10)))
		p.Write(pr.written, wbWords(pr.id, pr.written, int(n)))
		pr.writing = true
	case pr.left > 0:
		pr.left--
		if pr.id != 0 && rng.Chance(1, 2) {
			if pr.written/8%2 == 0 {
				p.Fdatasync()
			} else {
				p.Fsync()
			}
			return
		}
		p.Read(8*int64(rng.Below(uint64(w.sizes[pr.file]+sim.PageSize)/8)), 8*int(rng.Range(1, 8<<10)))
	default:
		p.Close()
		pr.closing = true
	}
}

// took takes the result of op, its last call, and reports whether it goes on: it stops at a
// call that failed unexcused.
func (pr *wbProc) took(op sim.Op) bool {
	w, p := pr.w, pr.p
	kind := op.Input[0] & 0xff
	if p.Errno != 0 && !pr.excused(op, kind) {
		w.errnoErr = fmt.Errorf("client %d's %+v failed with errno %d", pr.client, op, p.Errno)
		return false
	}
	switch {
	case kind == sim.FileOpen && p.Errno == 0:
		pr.ino = op.Output[1]
	case kind == sim.FileOpen:
		pr.open = false
		if pr.id != 0 {
			w.writers[pr.file] = nil
		}
	case kind == sim.FileWrite:
		pr.writing = false
		if p.Errno == 0 {
			pr.written = int64(op.Input[1] + op.Output[1])
			w.sizes[pr.file] = max(w.sizes[pr.file], pr.written)
		} else if p.Errno == int32(fsclient.ENOSPC) {
			w.enospc++
		}
		if p.Errno != 0 && pr.written >= w.sizes[pr.file] {
			pr.size = pr.written
		}
	case kind == sim.FileRead && p.Errno == 0 && cutShort(op, pr.mayEIO(op), w.hist.StoppedShort(pr.op), func(off, n uint64) bool { return w.lostUnheard(pr.ino, off, n) }):
		w.cut = append(w.cut, pr.op)
	case kind == sim.FileFsync && p.Errno != 0:
		pr.reported = w.s.Time()
	case kind == sim.FileClose:
		if pr.id != 0 {
			w.writers[pr.file] = nil
		}
		pr.open, pr.closing = false, false
	}
	if w.quiet && pr.id != 0 && pr.written >= w.sizes[pr.file] {
		pr.size = pr.written
	}
	return true
}

// excused reports whether op of kind may fail as it did: a write ENOSPC while a device refused a
// write through for space, any call EIO once the node took a new session since the handle opened,
// a read EIO of a chunk lost unheard (#226), and an fsync or close once a flush of its file failed since the handle opened or last failed.
func (pr *wbProc) excused(op sim.Op, kind uint64) bool {
	w, e := pr.w, pr.p.Errno
	if kind == sim.FileWrite && e == int32(fsclient.ENOSPC) && slices.ContainsFunc(w.noSpaceAt, func(t core.Tick) bool { return t >= op.Invoke && t <= op.Complete }) {
		return true
	}
	if e == int32(fsclient.EIO) && (pr.mayEIO(op) || kind == sim.FileRead && w.lostUnheard(pr.ino, op.Input[1], op.Input[2])) {
		return true
	}
	since := max(pr.openAt, pr.reported)
	return (kind == sim.FileFsync || kind == sim.FileClose) && (e == int32(fsclient.EIO) || e == int32(fsclient.ENOSPC)) && pr.ino != 0 &&
		slices.ContainsFunc(w.failedAt[pr.ino], func(t core.Tick) bool { return t > since && t <= op.Complete })
}

// cutShort reports whether read op, answered without an error, came back short of a failure the run excuses: any
// once its node took a new session (newSession), or, when the kernel stopped it at a failed READ (stopped), an EIO of
// the bytes it did not read that lost reports as a chunk lost unheard.
func cutShort(op sim.Op, newSession, stopped bool, lost func(off, n uint64) bool) bool {
	off, n, got := op.Input[1], op.Input[2], op.Output[1]
	return got < n && (newSession || stopped && lost(off+got, n-got))
}

// mayEIO reports whether op may fail EIO: once node 4 took a new session since the handle opened, or
// while node 4's locker relied on a lock of a session it left.
func (pr *wbProc) mayEIO(op sim.Op) bool {
	return pr.w.relied(op) || slices.ContainsFunc(pr.w.takenAt[1:], func(t core.Tick) bool { return t >= pr.openAt && t <= op.Complete })
}

// lostUnheard reports whether a read of n bytes at off in inode ino touches a chunk lost unheard: #226, which stays
// unfound until an operator gives it up, as the run's quiet time does.
func (w *wbRun) lostUnheard(ino, off, n uint64) bool {
	var kept []chunkstore.ChunkVersion
	for _, sr := range w.ns {
		for _, dm := range sr.dms {
			if d := dm.dl.D; d != nil && d.Replica() != nil {
				for pg := range w.pgs {
					kept = d.Replica().UnfoundKept(core.PGID{Pool: runPool, Index: pg}, kept)
				}
			}
		}
	}
	for _, k := range kept {
		if uint64(k.Chunk.Inode) == ino && uint64(k.Chunk.Index) >= off/core.ChunkSize && uint64(k.Chunk.Index) <= (off+max(n, 1)-1)/core.ChunkSize &&
			lostUnheard(k, len(w.wiped) > 0, w.whole(k.Chunk), w.acked) {
			return true
		}
	}
	return false
}

// whole is the newest version of chunk c each store's disk holds whole.
func (w *wbRun) whole(c core.ChunkID) []uint64 {
	var vs []uint64
	for _, sr := range w.ns {
		for _, dm := range sr.dms {
			if d := dm.dl.D; d != nil && d.Store() != nil {
				vs = append(vs, d.Store().Whole(runPool, c))
			}
		}
	}
	return vs
}

// lostUnheard reports whether k, a chunk a primary's decision left unfound at the version it kept, is #226's: a wipe
// destroyed every copy of the kept version, as no disk holds it or a later one whole, and no write of the chunk was
// answered OK with it or a later version, which would make the loss an acknowledged write's. A primary that activated
// the version served it, so a reader may have seen it, and peering can't tell, so the chunk stays unfound until an
// operator gives it up (docs/design/epochs.md).
func lostUnheard(k chunkstore.ChunkVersion, wiped bool, whole []uint64, acked map[chunkstore.ChunkVersion]bool) bool {
	for a := range acked {
		if a.Chunk == k.Chunk && a.Version >= k.Version {
			return false
		}
	}
	return wiped && !slices.ContainsFunc(whole, func(v uint64) bool { return v >= k.Version })
}

// wbGrow is the most a writer grows its file past the size it found.
const wbGrow = 4 << 20

// wbWords is n bytes at off as handle id writes them for sim.CloseToOpen.
func wbWords(id uint64, off int64, n int) []byte {
	b := make([]byte, n)
	for i := 0; i+8 <= n; i += 8 {
		binary.LittleEndian.PutUint64(b[i:], id<<32|uint64(off+int64(i))/8)
	}
	return b
}

// faults runs d of faults, each up to two heartbeats after the last: a voter crashed, the leader
// among them, storage node 5 or 6 crashed, a link between a voter and a storage node cut, or node
// 4's session evicted.
func (w *wbRun) faults(d core.Tick) {
	end := w.s.Time() + d
	for w.s.Time() < end && w.errnoErr == nil && !w.stopped() {
		w.until(core.Tick(w.rng.Below(uint64(2*Interval))), func() bool { return false })
		down := 0
		for i := range w.vs {
			if !w.s.Node(uint32(i) + firstVoter).Up() {
				down++
			}
		}
		kinds := uint64(5)
		if w.pauses {
			kinds++
		}
		switch w.rng.Below(kinds) {
		case 0:
			if l := w.nodesRun.leader(); l >= 0 && down == 0 {
				w.crash(uint32(l)+firstVoter, 300_000+core.Tick(w.rng.Below(uint64(5*Interval))), end)
			}
		case 1:
			if down == 0 {
				w.crash(firstVoter+uint32(w.rng.Below(3)), 300_000+core.Tick(w.rng.Below(uint64(5*Interval))), end)
			}
		case 2:
			a, b := firstVoter+uint32(w.rng.Below(3)), firstStore+uint32(w.rng.Below(uint64(len(devicesOn))))
			w.s.Partition(a, b, false)
			w.cuts = append(w.cuts, cut{a, b, w.s.Time() + 500_000 + core.Tick(w.rng.Below(uint64(8*Interval)))})
		case 3:
			if w.pauseStores {
				w.pauseStore()
				break
			}
			w.crash(firstStore+1+uint32(w.rng.Below(2)), 100_000+core.Tick(w.rng.Below(uint64(12*Interval))), end)
		case 4:
			w.evict()
		case 5:
			w.pause()
		}
	}
	w.stopAtEnd()
}

// run commits the volume and its files, starts the processes once the mount is ready, runs the
// faults once node 4 holds a grant or wbGrantWithin passed, then, once no node stands still, the quiet
// time, and checks every invariant.
func (w *wbRun) run() (wbCounts, error) {
	if err := w.volumes(); err != nil {
		return w.wbCounts, err
	}
	for i := range wbFiles + w.lockFile {
		if err := w.commit(fmt.Sprintf("file %d's create", i), 1, func(a *meta.RoundShard) bool { _, ok := attrOf(a, 1, fileIno(i)); return ok }, func(fs *meta.FS, _ *meta.RoundShard) error {
			return fs.Create(meta.RootInode, meta.RootInode, fileName(i), fileIno(i), &meta.Attr{Mode: meta.ModeFile | 0o644, Nlink: 1}, nil, 1)
		}); err != nil {
			return w.wbCounts, err
		}
	}
	if !w.until(setupWithin, func() bool { return w.mounted }) {
		return w.wbCounts, fmt.Errorf("at %d the mount is not ready: %q", w.s.Time(), w.g.VolumeMissing())
	}
	w.started = true
	w.until(wbGrantWithin, func() bool { return w.grant > 0 })
	if w.behind != nil {
		k := 1 + int(w.behind.Below(2))
		if err := w.leaveBehind(w.ns[k], w.ns[3-k]); err != nil {
			return w.wbCounts, errors.Join(err, w.inv.Check())
		}
	}
	w.faults(wbFaultFor)
	for i := range w.cuts {
		w.cuts[i].healAt = 0
	}
	w.until(3*meta.SessionLease, w.running)
	w.quiet = true
	w.until(wbQuiet, func() bool { w.giveUpUnfound(); return w.errnoErr != nil })
	w.heldErr = unheld(w.acked, w.whole)
	if err := w.readBack(); err != nil {
		return w.wbCounts, err
	}
	w.t.Logf("at %d: %+v, sizes %v, %d give-ups, %d bytes read back", w.s.Time(), w.wbCounts, w.sizes, w.gaveUp, w.backBytes)
	if err := w.inv.Check(); err != nil {
		return w.wbCounts, err
	}
	return w.wbCounts, w.stuck()
}

// giveUpUnfound gives up, as an operator would, every interval whose primary reports chunks unfound once no candidate
// is left, which the leader checks: a wipe can leave a chunk unfound for good though a member holds an acknowledged
// version of it whole (#187), and the give-up keeps that version, so the run still reads every acknowledged write.
func (w *wbRun) giveUpUnfound() {
	if now := int(w.s.Time()); now >= w.giveUpAt {
		w.giveUpAt = now + int(Interval)
	} else {
		return
	}
	l := w.nodesRun.leader()
	if l < 0 {
		return
	}
	c := w.vs[l].h.Control()
	ctx := w.s.Node(uint32(l) + firstVoter).Context()
	for _, p := range c.Table().Pools {
		for i := range p.PGs {
			pg := core.PGID{Pool: p.ID, Index: uint32(i)}
			x := chunkstore.PGInterval{PG: pg, Interval: p.PGs[i].Interval}
			if ld := c.Lead(pg); ld != nil && ld.Active && ld.Interval == x.Interval && len(ld.Chunks) > 0 && c.GiveUp(ctx.Now, pg, x.Interval) == nil {
				if _, done := c.GivenUp(x); !done {
					w.gaveUp++
				}
			}
		}
	}
}

// running reports whether no node of the run stands still: a pause drawn near the faults' end
// outlasts them.
func (w *wbRun) running() bool {
	return !slices.ContainsFunc(w.ns, func(sr *storeRep) bool { return w.s.Node(sr.id).Paused() })
}

// wbSeeds is how many seeds TestMountsWriteBackUnderTheLeadersGrants runs from wbFirstSeed: one
// shows each of wbCounts.short's counts on amd64 and on arm64, whose runs of a seed differ.
const wbFirstSeed, wbSeeds = 0, 11

// short names the counts that show nothing a write-back run's seeds should show together.
func (c *wbCounts) short() []string {
	var s []string
	for _, n := range []struct {
		name string
		n    int
	}{{"flushes", c.flushes}, {"shrinks", c.shrinks}, {"spentThroughs", c.spentThroughs}, {"refills", c.refills}, {"early", c.early}, {"enospc", c.enospc}, {"lagged", c.lagged}, {"reading", c.reading}, {"newSessions", c.newSessions}} {
		if n.n == 0 {
			s = append(s, n.name)
		}
	}
	return s
}

// Over its seeds, the write-back run's mount buffers under the leader's grants with nothing
// acknowledged lost across a storage disk wiped, which rejoins as a new disk, no granted flush refused for space, no flush granted under a session no
// answer granted, each flush's failure reported at a FSYNC or FLUSH of each handle, and each
// primary's facts counting the chunk copies each member lacks; and the runs show grants shrinking
// as the pool fills, budgets used up with writes sent through until the next answer, which gives
// the budget back, early heartbeats, writes refused past write_limit, a member lacking two
// chunk copies or more, and a primary with a recovery read out. Node 4 stops past its session lease
// as the faults end, so its mount takes a new session, whose first heartbeat holds no grant.
func TestMountsWriteBackUnderTheLeadersGrants(t *testing.T) {
	var all wbCounts
	wiped, behinds := 0, 0
	seeds.Run(t, wbFirstSeed, wbSeeds, func(seed uint64) {
		w := newWbRun(t, seed)
		w.drawStoreWipes(seed)
		w.drawBehind(seed)
		w.wipeOne, w.endPause = true, 2*meta.SessionLease
		c, err := w.run()
		if err == nil {
			err = w.rejoined()
		}
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		all.add(c)
		wiped, behinds = wiped+len(w.wiped), behinds+w.behinds
	})
	t.Logf("%+v, %d disks wiped, %d nodes restarted beside a leader left behind", all, wiped, behinds)
	if s := all.short(); seeds.Default() && len(s) != 0 {
		t.Errorf("over the seeds no run showed %v", s)
	}
}

// A daemon whose Buffer drops its reuse budget, reusing its grant for the whole session lease,
// buffers past the budget the leader's last answer gave, which fails a write-back run, and the
// node's facts at the first sight of it show the grant used past its budget.
func TestAPlantedGrantClientBugFailsTheWriteBackRun(t *testing.T) {
	for seed := range uint64(wbSeeds) {
		w := newWbRun(t, wbFirstSeed+seed)
		w.sr.nl.N.Grants().PlantWholeLease()
		if _, err := w.run(); err != nil && strings.Contains(err.Error(), invWbBudget) {
			if over := w.ring.firstGrants(w.sr.id); over == "" {
				t.Errorf("seed %d: node %d's facts at the first sight of the break show no grant past its budget:\n%v", wbFirstSeed+seed, w.sr.id, err)
			}
			return
		}
	}
	t.Errorf("no planted run of seeds %d to %d broke %q", wbFirstSeed, wbFirstSeed+wbSeeds-1, invWbBudget)
}

// Seed 28 crashes a store whose cleaner had freed a segment holding blocks a gated write overwrote after the replay
// floor: replay held the write again, the rebuilt index mapped the blocks into the segment, reused for metadata,
// and the decision's mapping of the write panicked on the usage table.
func TestTheWriteBackRunSurvivesSeed28sReplayHeldOverwrite(t *testing.T) {
	if _, err := newWbRun(t, 28).run(); err != nil {
		t.Fatal(err)
	}
}

// Seed 151 crashes a storage node that then leads its PGs again, and a read of a chunk written
// while it was down reached it before recovery copied the chunk: it answered from its own missing
// list, and the mount failed the read EIO though the other member held the chunk.
func TestTheWriteBackRunSurvivesSeed151sReadAtARejoinedPrimary(t *testing.T) {
	if _, err := newWbRun(t, 151).run(); err != nil {
		t.Fatal(err)
	}
}

// Seed 37, with clocks slewed: the run's shard map drops the first data group before its leader
// reached the replica placed on node 4's disk 2, whose rounds held only its boot state; no
// checkpoint wrote that again, so it held the disk's replay floor at 0, nothing was cleanable, and
// the store stopped for no free segment with its PGs below min_live.
func TestTheWriteBackRunSurvivesSeed37sReplicaItsLeaderNeverReached(t *testing.T) {
	if _, err := newWbRun(t, 37).run(); err != nil {
		t.Fatal(err)
	}
}

// Seed 17: a fence takes session 2 while a WRITE's flush waits refused for want of pool; the take
// fails the flush, the WRITE sends its own chunk write, held as the lease lapsed, and the take then
// dropped it with the held writes it had failed, so the WRITE waited for ever.
func TestTheWriteBackRunSurvivesSeed17sWriteSentWhileATakeFailsItsFlush(t *testing.T) {
	if _, err := newWbRun(t, 17).run(); err != nil {
		t.Fatal(err)
	}
}

// Seed 237: a restarted primary lacking chunks held each resend of a client's 4 MiB writes as a
// further copy, until its buffer pool was full and the recovery its holds waited on could not
// receive the chunk, so the writes waited for ever.
func TestTheWriteBackRunSurvivesSeed237sResentWritesHeldAtARecoveringPrimary(t *testing.T) {
	if _, err := newWbRun(t, 237).run(); err != nil {
		t.Fatal(err)
	}
}

// Seed 3454, on amd64: node 6's disk, slowed 99 times, holds a member write of PG 1.3 behind the
// chunks PG 1.2's recovery copies onto it, one 14-block record a 99 ms flush.
func TestTheWriteBackRunSurvivesSeed3454sWriteBehindRecoveryOnASlowDisk(t *testing.T) {
	if _, err := newWbRun(t, 3454).run(); err != nil {
		t.Fatal(err)
	}
}
