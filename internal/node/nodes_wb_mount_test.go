package node

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// start wires the mount into a boot of node 4.
func (w *wbRun) start(sr *storeRep, _ *sim.Node, _ core.NodeID) { sr.nl.WriteBack = wbWriteBack }

func (w *wbRun) adopt(_ *core.Context, acts []core.Action) []core.Action { return acts }

func (w *wbRun) before(ctx *core.Context, ev *core.Event) {
	w.answered(ctx, ev)
	w.resumed(ev)
}

// noteFlush notes the chunk writes of the mount's output.
func (w *wbRun) noteFlush(c *core.Context) {
	w.ungreet(c)
	w.see(w.g, w.s.Time())
	w.budget()
	for i := range w.out.Actions {
		w.sentWrite(c, &w.out.Actions[i])
	}
}

// done does node 4's steps, attaching the mount, and notes its grants and heartbeats.
func (w *wbRun) done(ctx *core.Context) {
	p := &w.sr.nl
	for _, s := range p.Steps {
		w.mounted = w.mounted || s == StepAttach
		w.exited = w.exited || s == StepStop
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

// sentWrite notes a chunk write the mount sends: a granted flush, which must go under a session a
// grant was held under, or a write sent through.
func (w *wbRun) sentWrite(c *core.Context, a *core.Action) {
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

// answeredWrite notes a device's answer to a granted flush: refused for space breaks invWbGranted, and
// any other failure may fail the next fsync or close of each handle of its file.
func (w *wbRun) answeredWrite(c *core.Context, ev *core.Event) {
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
