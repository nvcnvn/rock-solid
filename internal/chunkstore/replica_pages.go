package chunkstore

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// peerSizes cuts peering's long messages: page is the most chunks a member names in one message of its answer, part the most
// one part of a missing list names, so no PG outgrows a message (core.MaxMsgData), and window the pages and parts one loop
// has under way with one disk, for all the PGs it leads, so they never fill the link, which the TCP driver closes at 32 MiB queued.
// pgs is how many PGs have pages past their first under way: a primary holds each member's whole answer for a PG until it decides, some 300 bytes a chunk together and twice that while it does.
type peerSizes struct{ page, part, window, pgs int }

// defaultPeerSizes are about 64 KiB a page or part, and 1 MiB of them a disk. Larger ones save round trips, but a page holds its
// member's loop while it reads the index, and other PGs' reads and writes wait for that.
var defaultPeerSizes = peerSizes{page: 800, part: 2600, window: 16, pgs: 4}

// pager is a replica's side of peering in pages: whether anything came since peerSend last looked that may let it send, the requests it has yet to answer, the pass it last took a step in, the number its answers carry beside their PG's lists (answerOf), the
// pages and parts under way by disk, the missing lists it has some parts of, those it has whole and is to persist, and by PG the answer it last dropped ended punches for.
type pager struct {
	peerSizes
	due      bool
	asks     []peerAsk
	stepAt   core.Tick
	answerNo uint64
	windows  []diskWindow
	parts    []listParts
	lists    []listParts
	ended    []endedDrop
}

// pagePlants remove one rule each of peering in pages (the peerpages model's negative configurations): mixAnswers puts pages of two
// runs or answer numbers together, pageOfAnyPeering takes a page of an earlier peering or interval, silentAnswer leaves
// the number as it was when a left disk dropped versions, the disk an ended punch or a primary's own copy of an earlier interval came to count, and silentList when a list was logged, halfAnswers counts a member from its first page, mixLists puts parts of two lists together,
// firstPartLogs persists a list at its first part, and pageAnywhere takes a page whichever chunk it goes on behind.
type pagePlants struct {
	mixAnswers, pageOfAnyPeering, silentAnswer, silentList, halfAnswers, mixLists, firstPartLogs, pageAnywhere bool
}

// gather is what a peering holds of disk's answer until it has the last page: the run and the answer number the pages
// carry, the page to ask for next, whether it is asked for and whether that went unanswered before, and what the pages before it said.
type gather struct {
	disk        uint32
	run, answer uint64
	page        uint32
	out, late   bool
	since       core.Tick
	chunks      []ChunkPeer
	images      []ChunkVersion
}

// takePage adds a member's page to what the lead's peering holds of its answer, and the whole answer to the peering once it is
// the last. A page of another run or answer number than those before it was made from another state: the answer starts again. One that goes on behind another chunk than the last here is no part of it.
func (r *Replica) takePage(ctx *core.Context, disk uint32, p *Peering, out *ReplicaOutput) {
	i := r.lead(p.PG.PG)
	if i < 0 {
		return
	}
	r.pager.due = true
	l := &r.leads[i]
	if l.peer == nil || l.peer.decided || (l.peer.id != p.ID || l.interval != p.PG.Interval) && !r.plant.pageOfAnyPeering {
		return
	}
	j := slices.IndexFunc(l.peer.gathers, func(g gather) bool { return g.disk == disk })
	if j < 0 || l.peer.gathers[j].page != p.Page {
		return
	}
	g := &l.peer.gathers[j]
	if g.page > 0 && (g.run != p.Run || g.answer != p.Answer) && !r.plant.mixAnswers {
		*g = gather{disk: disk}
		return
	}
	if g.after() != p.After && !r.plant.pageAnywhere {
		// Of an answer this one was started again after: its first page may have ended at another chunk.
		return
	}
	g.out, g.late = false, false
	g.run, g.answer, g.page = p.Run, p.Answer, g.page+1
	g.chunks, g.images = append(g.chunks, p.Chunks...), append(g.images, p.Images...)
	if p.Last || r.plant.halfAnswers {
		rp := peerReply{disk: disk, decided: p.Decided, run: g.run, answer: g.answer, lost: p.Lost, chunks: g.chunks, images: g.images}
		l.peer.gathers = slices.Delete(l.peer.gathers, j, j+1)
		r.peerReply(ctx, i, rp, out)
	}
}

// peerSend asks for the next page of every answer and sends the next part of every list whose last one was taken, as far as
// peerSizes.window lets it: first pages and lists before later pages, so a small PG waits for no large one, what went unanswered last, so what a member cannot answer yet keeps the window from no other PG, and PGs in order, so the first is served soon.
// Its walk over every PG is skipped until due: each event of the loop comes here, client writes to other PGs too.
func (r *Replica) peerSend(ctx *core.Context, out *ReplicaOutput) {
	if !r.pager.due {
		return
	}
	r.pager.due = false
	if !slices.ContainsFunc(r.leads, func(l lead) bool { return l.peer != nil }) {
		return
	}
	r.pager.windows = r.pager.windows[:0]
	window := func(disk uint32) *int {
		j := slices.IndexFunc(r.pager.windows, func(w diskWindow) bool { return w.disk == disk })
		if j < 0 {
			r.pager.windows = append(r.pager.windows, diskWindow{disk: disk})
			j = len(r.pager.windows) - 1
		}
		return &r.pager.windows[j].out
	}
	for i := range r.leads {
		if pr := r.leads[i].peer; pr != nil {
			for j := range pr.gathers {
				if g := &pr.gathers[j]; r.awaits(ctx, g.since, &g.out, &g.late, out) {
					*window(g.disk)++
				}
			}
			for j := range pr.replies {
				if rp := &pr.replies[j]; r.awaits(ctx, rp.since, &rp.out, &rp.late, out) {
					*window(rp.disk)++
				}
			}
		}
	}
	on := 0
	for i := range r.leads {
		if pr := r.leads[i].peer; pr != nil && pr.on && r.gathering(pr) {
			on++
		}
	}
	for turn := range 3 {
		for i := range r.leads {
			l := &r.leads[i]
			if l.peer == nil {
				continue
			}
			if turn == 1 && !l.peer.on {
				if on >= r.pager.pgs || !r.firstPagesIn(l) {
					continue
				}
				l.peer.on = true
				on++
			}
			for j := range l.peer.gathers {
				if g := &l.peer.gathers[j]; !g.out && g.turn() == turn && (g.disk == r.cfg.Disk || r.reachable(g.disk)) {
					if w := window(g.disk); *w < r.pager.window {
						*w, g.out, g.since = *w+1, true, ctx.Now
						r.armPeer(ctx, ctx.Now+RetryAfter, out)
						r.askPage(l, g, out)
					}
				}
			}
			if l.peer.decided {
				r.sendParts(ctx, l, turn, window, out)
			}
		}
	}
}

// gathering reports whether a page or part of the peering is under way or next to ask for: one that only waits for what
// went unanswered keeps no other PG from its pages.
func (r *Replica) gathering(pr *peering) bool {
	return slices.ContainsFunc(pr.gathers, func(g gather) bool {
		return !g.late && (g.out || g.page > 0 && (g.disk == r.cfg.Disk || r.reachable(g.disk)))
	}) || slices.ContainsFunc(pr.replies, func(rp peerReply) bool { return rp.out && !rp.late })
}

// firstPagesIn reports whether the lead's peering is past the first page of every member it cannot decide without, one of which
// still to come up would have it hold the others' chunks meanwhile, and has a later one to ask for.
func (r *Replica) firstPagesIn(l *lead) bool {
	_, e := r.table.entry(l.pg)
	return !slices.ContainsFunc(l.peer.gathers, func(g gather) bool { return g.page == 0 && upIn(e, g.disk, e.Interval) }) &&
		slices.ContainsFunc(l.peer.gathers, func(g gather) bool { return g.turn() == 1 && !g.out })
}

// awaits reports whether what is out since since may still be answered: after RetryAfter it is late, and asked for again.
func (r *Replica) awaits(ctx *core.Context, since core.Tick, isOut, late *bool, out *ReplicaOutput) bool {
	if *isOut && ctx.Now-since >= RetryAfter {
		*isOut, *late = false, true
	}
	if *isOut {
		r.armPeer(ctx, since+RetryAfter, out)
	}
	return *isOut
}

// turn is when peerSend asks for g's next page: among the first pages, the later ones or those that went unanswered.
func (g *gather) turn() int {
	switch {
	case g.late:
		return 2
	case g.page > 0:
		return 1
	}
	return 0
}

// after is the chunk the next page of the answer goes on behind, none before the first.
func (g *gather) after() core.ChunkID {
	if n := len(g.chunks); n > 0 {
		return g.chunks[n-1].Chunk
	}
	return core.ChunkID{}
}

// diskWindow is the pages and parts under way with a disk.
type diskWindow struct {
	disk uint32
	out  int
}

func (r *Replica) askPage(l *lead, g *gather, out *ReplicaOutput) {
	after := g.after()
	if g.disk == r.cfg.Disk {
		r.queueAsk(peerAsk{id: l.peer.id, epoch: r.table.Epoch, pg: l.pg, interval: l.interval, local: true, page: g.page, after: after})
		return
	}
	r.frame = AppendPeering(r.frame[:0], &Peering{Kind: KindPeer, ID: l.peer.id, PG: PGFields{Epoch: r.table.Epoch, PG: l.pg, Interval: l.interval}, Disk: g.disk, Page: g.page, After: after})
	r.sendFrame(r.addr(g.disk), out)
}

// sendParts sends each up member of the lead's interval that has not persisted its list the next part of it, persisting
// this disk's own unless it is in flight, those that went unanswered in peerSend's last turn and the others in its first.
func (r *Replica) sendParts(ctx *core.Context, l *lead, turn int, window func(uint32) *int, out *ReplicaOutput) {
	p, e := r.table.entry(l.pg)
	for j := range l.peer.replies {
		rp := &l.peer.replies[j]
		if rp.out || turn != 0 && !rp.late || turn != 2 && rp.late || !upIn(e, rp.disk, e.Interval) || slices.Contains(l.peer.acked, rp.disk) {
			continue
		}
		if rp.disk == r.cfg.Disk {
			if !slices.ContainsFunc(r.persists, func(q persistReq) bool { return q.local && q.pg == l.pg && q.interval == l.interval }) && r.step(ctx, out) {
				rp.out, rp.since = true, ctx.Now
				r.armPeer(ctx, ctx.Now+RetryAfter, out)
				r.persist(ctx, persistReq{pg: l.pg, interval: l.interval, local: true}, uint32(len(p.PGs)), rp.list, rp.imaged)
			}
			continue
		}
		w := window(rp.disk)
		if *w >= r.pager.window || !r.reachable(rp.disk) {
			continue
		}
		*w, rp.out, rp.since = *w+1, true, ctx.Now
		r.armPeer(ctx, ctx.Now+RetryAfter, out)
		at := int(rp.part) * r.pager.part
		m := &Peering{Kind: KindPersist, ID: l.peer.id, PG: PGFields{Epoch: r.table.Epoch, PG: l.pg, Interval: l.interval}, Disk: rp.disk, Run: rp.run, Page: rp.part,
			Missing: partOf(rp.list, at, r.pager.part), Images: partOf(rp.imaged, at, r.pager.part), Last: max(len(rp.list), len(rp.imaged)) <= at+r.pager.part}
		r.frame = AppendPeering(r.frame[:0], m)
		r.sendLong(ctx, r.addr(rp.disk), out)
	}
}

func partOf(cvs []ChunkVersion, at, n int) []ChunkVersion {
	return cvs[min(at, len(cvs)):min(at+n, len(cvs))]
}

// listParts is a missing list a member has the first parts of, in memory: it persists a list whole or not at all, so its
// store logs one decision's list with its marker as one operation.
type listParts struct {
	peer            core.NodeID
	id              core.RequestID
	epoch           uint64
	pg              core.PGID
	interval        uint32
	next            uint32
	missing, images []ChunkVersion
}

// step takes this pass's one step of peering: a page read, a list persisted, or a PG decided or activated. A step reads the index
// for each of its chunks, for milliseconds, and the disk's heartbeat and other PGs' reads and writes wait for the pass's end.
// false says another took it, and has the next pass come at once.
func (r *Replica) step(ctx *core.Context, out *ReplicaOutput) bool {
	if r.pager.stepAt == ctx.Now {
		r.pager.due = true
		r.armPeer(ctx, ctx.Now+1, out)
		return false
	}
	r.pager.stepAt = ctx.Now
	return true
}

// persistWhole persists the first list a member has whole, and drops those of a peering it heard a newer one after.
func (r *Replica) persistWhole(ctx *core.Context, out *ReplicaOutput) {
	r.pager.lists = slices.DeleteFunc(r.pager.lists, func(l listParts) bool { return !r.newestHeard(l.pg, l.interval, peeringID{l.peer, l.id}) })
	if len(r.pager.lists) == 0 || !r.step(ctx, out) {
		return
	}
	l := r.pager.lists[0]
	r.pager.lists = slices.Delete(r.pager.lists, 0, 1)
	p, _ := r.table.entry(l.pg)
	r.persist(ctx, persistReq{peer: l.peer, msgID: l.id, pg: l.pg, interval: l.interval}, uint32(len(p.PGs)), l.missing, l.images)
	if len(r.pager.lists) > 0 {
		r.armPeer(ctx, ctx.Now+1, out)
	}
}

// takePart adds a part of a missing list to those before it, or asks the primary for the one it misses. It returns the whole list with the last.
func (r *Replica) takePart(ctx *core.Context, peer core.NodeID, p *Peering, out *ReplicaOutput) (missing, images []ChunkVersion, whole bool) {
	j := slices.IndexFunc(r.pager.parts, func(l listParts) bool { return l.pg == p.PG.PG })
	if j < 0 {
		r.pager.parts = append(r.pager.parts, listParts{pg: p.PG.PG})
		j = len(r.pager.parts) - 1
	}
	l := &r.pager.parts[j]
	if (l.peer != peer || l.id != p.ID || l.interval != p.PG.Interval) && !r.plant.mixLists || p.Page == 0 {
		*l = listParts{peer: peer, id: p.ID, epoch: p.PG.Epoch, pg: p.PG.PG, interval: p.PG.Interval}
	}
	if p.Page == l.next {
		l.next++
		l.missing, l.images = append(l.missing, p.Missing...), append(l.images, p.Images...)
		if p.Last || r.plant.firstPartLogs {
			missing, images = l.missing, l.images
			r.pager.parts = slices.Delete(r.pager.parts, j, j+1)
			return missing, images, true
		}
	}
	r.frame = AppendPeering(r.frame[:0], &Peering{Kind: KindPersistAck, ID: p.ID, PG: p.PG, Disk: r.cfg.Disk, Page: l.next, More: true})
	r.sendFrame(peer, out)
	return nil, nil, false
}
