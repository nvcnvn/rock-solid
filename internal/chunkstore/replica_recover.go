package chunkstore

import (
	"errors"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// maxRecoveries is how many chunks a replica recovers at once across the PGs it leads: recovery's
// throttle. Of these, at most one copies onto any one disk, but for chunks a client write waits on.
const maxRecoveries = 4

// maxHeld is how many client writes a lead holds before it refuses a partial-block write to a chunk
// whose kept version it lacks, which waits for that chunk's recovery.
const maxHeld = 64

// maxSessionWaits is how many writes wait for a session table newer than the store's before the
// replica refuses more.
const maxSessionWaits = 64

// recoverChunk is a chunk the lead's peering left some up member of its interval lacking: its kept
// version, the members to recover it to by their place in the interval's members, and whether a
// recovery of it is under way.
type recoverChunk struct {
	chunk   core.ChunkID
	kept    uint64
	targets uint8
	busy    bool
	// wait is set once a read of the chunk failed, until the next retry; failed is the members,
	// by place, a read failed at, which are tried last, and rotten those whose image failed its
	// checksum, or, down for a full log, that answered missing or with a version other than kept,
	// which are no source in this interval. urgent is set once a client waits on the
	// chunk, and write once a client write does.
	wait   bool
	failed uint8
	rotten uint8
	urgent bool
	write  bool
	// full is the members, by place, down for a full log that hold the kept version clean, which serve as sources, or, once
	// no source is left, that a read is to find out about. formerLacks is the lead's formers, by place, that answered a
	// read without the kept version whole.
	full, formerLacks uint8
}

// maxFormers is the most former disks a lead reads a chunk from: formerLacks has a bit for each.
const maxFormers = 8

// recovery is a chunk being recovered onto the members at places targets: its image read from disk
// from at slot src of the members, by store request read or by network request rid from the loop at
// source, then its recovery write, store request req, ordered and sent like any write. A from of 0
// is a recovery that needs no source.
type recovery struct {
	pg       core.PGID
	interval uint32
	todo     int
	targets  uint8
	src      int
	from     uint32
	read     uint64
	rid      core.RequestID
	source   core.NodeID
	req      uint64
	sent     lease.Time
}

// planRecovery lists, as the lead activates, each chunk its decision left a member lacking, from
// the missing lists it had the members persist and its own copy, which lacks the kept version where
// a merge on it waits, and starts tracking the blocks the interval's writes cover in each.
func (r *Replica) planRecovery(l *lead, pr *peering, e *PGEntry) {
	l.todo, l.cursor, l.listed, l.reported, l.urgent, l.dry = l.todo[:0], 0, [maxMembers]int{}, false, l.urgent[:0], false
	slot := func(disk uint32) int {
		return slices.IndexFunc(e.Members, func(m Member) bool { return m.Disk == disk })
	}
	for _, rp := range pr.replies {
		s := slot(rp.disk)
		if s < 0 || s >= maxMembers || !upIn(e, rp.disk, e.Interval) || r.plant.recoverSelfOnly && rp.disk != r.cfg.Disk {
			continue
		}
		for _, cv := range rp.list {
			l.todo = append(l.todo, recoverChunk{chunk: cv.Chunk, kept: cv.Version, targets: 1 << s})
		}
	}
	if s := slot(r.cfg.Disk); s >= 0 && s < maxMembers {
		for _, k := range pr.kept {
			if k.lacking {
				l.todo = append(l.todo, recoverChunk{chunk: k.chunk, kept: k.kept, targets: 1 << s})
			}
		}
	}
	slices.SortFunc(l.todo, func(a, b recoverChunk) int { return compareChunk(a.chunk, b.chunk) })
	n := 0
	for _, t := range l.todo {
		if n > 0 && l.todo[n-1].chunk == t.chunk {
			l.todo[n-1].targets |= t.targets
			continue
		}
		l.todo[n] = t
		n++
	}
	l.todo = l.todo[:n]
	for i := range l.todo {
		t := &l.todo[i]
		for s := range maxMembers {
			if t.targets&(1<<s) != 0 {
				l.listed[s]++
			}
		}
		r.st.Cover(l.pg.Pool, t.chunk, l.interval)
	}
	r.fullSources(l, pr, e)
}

// degraded is how far the lead's PG is from whole: its members not up and those still lacking a
// chunk.
func (r *Replica) degraded(l *lead, e *PGEntry) int {
	n := 0
	for s, m := range e.Members {
		if m.Mark != MarkUp || s < maxMembers && l.listed[s] > 0 {
			n++
		}
	}
	return n
}

// next is the lead's first chunk to recover that no recovery has under way, or -1: one a client
// write waits on, one only a read waits on while the lead has room for it and no copy under way
// writes to its targets, at places busy, else the first such from where the pass of recoverWork
// stands.
func (l *lead) next(busy uint8) (j int, urgent bool) {
	for k := 0; k < len(l.urgent); {
		t := &l.todo[l.urgent[k]]
		switch {
		case t.targets == 0:
			t.urgent, t.write = false, false
			l.urgent = slices.Delete(l.urgent, k, k+1)
			continue
		case !t.busy && !t.wait && (t.write || !l.roomless && l.copyable(t, busy)):
			return l.urgent[k], true
		}
		k++
	}
	if l.roomless || l.lacking()&^l.full&^busy == 0 || l.dry && busy&l.dryBusy == l.dryBusy {
		return -1, false
	}
	from := max(l.cursor, l.scan)
	for j := from; j < len(l.todo); j++ {
		switch t := &l.todo[j]; {
		case t.targets == 0:
			if j == l.cursor {
				l.cursor++
			}
		case !t.busy && !t.wait && l.copyable(t, busy):
			return j, false
		}
	}
	if from <= l.cursor {
		l.dry, l.dryBusy = true, busy
	}
	return -1, false
}

// lacking is the places of the members that still lack a chunk, which no chunk left targets outside.
func (l *lead) lacking() uint8 {
	var p uint8
	for s, n := range l.listed {
		if n > 0 {
			p |= 1 << s
		}
	}
	return p
}

// copyable reports whether chunk t has a target with room and none a copy under way writes to,
// at places busy: a member's log takes a client write after the records ahead of it, so it
// queues behind one chunk of this replica's recovery, not maxRecoveries.
func (l *lead) copyable(t *recoverChunk, busy uint8) bool {
	c := t.targets &^ l.full
	return c != 0 && c&busy == 0
}

// pending is the place in todo of chunk c while a member still lacks it, or -1.
func (l *lead) pending(c core.ChunkID) int {
	if l.cursor >= len(l.todo) {
		return -1
	}
	j, ok := slices.BinarySearchFunc(l.todo[l.cursor:], c, func(t recoverChunk, c core.ChunkID) int { return compareChunk(t.chunk, c) })
	if !ok || l.todo[l.cursor+j].targets == 0 {
		return -1
	}
	return l.cursor + j
}

// urge has recovery take chunk c, which a client write or read waits on, before the lead's other
// chunks. A chunk a write waits on is copied past the grants' room, since stopping it would hold the
// write for good; one only reads wait on waits for room, as a read that waits loses nothing.
func (l *lead) urge(c core.ChunkID, write bool) {
	j := l.pending(c)
	if j < 0 {
		return
	}
	if t := &l.todo[j]; !t.urgent {
		t.urgent = true
		l.urgent = append(l.urgent, j)
	}
	l.todo[j].write = l.todo[j].write || write
}

// urgeListed urges the recovery of a chunk the disk lists, which a read found as err: the read is refused, and its client
// retries until the copy lands rather than fail while other members hold the chunk.
func (r *Replica) urgeListed(pg core.PGID, c core.ChunkID, err error) {
	if i := r.lead(pg); i >= 0 && r.leads[i].active && errors.Is(err, ErrMissing) {
		r.leads[i].urge(c, false)
	}
}

// recoverWork starts recoveries while fewer than maxRecoveries run: each time the next chunk of
// the active lead whose PG is most degraded, the lower PG first among equals, a chunk a client
// write waits on before any other.
func (r *Replica) recoverWork(ctx *core.Context, out *ReplicaOutput) {
	for i := range r.leads {
		r.leads[i].scan = 0
	}
	for len(r.recs) < maxRecoveries && !r.plant.noRecovery {
		best, bestN, bestJ, bestU := -1, 0, -1, false
		for i := range r.leads {
			l := &r.leads[i]
			_, e := r.table.entry(l.pg)
			if !l.active || l.asking || e == nil || e.Interval != l.interval {
				continue
			}
			var busy uint8
			if l.cursor < len(l.todo) {
				busy = r.copyingOnto(e)
			}
			if j, u := l.next(busy); j >= 0 {
				if n := r.degraded(l, e); best < 0 || u && !bestU || u == bestU && n > bestN {
					best, bestN, bestJ, bestU = i, n, j, u
				}
			}
		}
		if best < 0 {
			return
		}
		if !bestU {
			r.leads[best].scan = bestJ + 1
		}
		r.startRecovery(ctx, best, bestJ, out)
	}
}

// startRecovery reads chunk j of lead i's list from a source, an up member of the interval that
// holds the kept version and lacks nothing of it, or a member down for a full log that held it clean at peering: the primary itself if it can, even one that lists
// the chunk only for versions of its own its index never mapped, else the first such member, up ones before full ones,
// those a read already failed at last. A chunk no member keeps anything of needs no source. One no member can be a source of
// is unfound, its held writes answered so, and is read at the kept version from the lead's first reachable former that
// has not answered without it, whether or not its decision heard that disk, and left listed for this interval once none
// is left; one whose sources the replica cannot reach yet is tried again at the next retry.
func (r *Replica) startRecovery(ctx *core.Context, i, j int, out *ReplicaOutput) {
	l := &r.leads[i]
	_, e := r.table.entry(l.pg)
	t := &l.todo[j]
	copies := t.targets
	if t.write && r.roomRefused(ctx, e, t.targets) != 0 {
		r.refuseHeldFor(ctx, i, t.chunk, out)
		t.write = false
	}
	if !t.write && !r.plant.copyPastGrants {
		if r.grantsAsOf < l.learned && !r.plant.copyBeforeGrants {
			l.roomless = true
			return
		}
		no := r.noRoom(ctx, e, t.targets)
		l.full |= no & leavingAt(e)
		if no&^l.full != 0 {
			l.roomless = true
			return
		}
		if copies &^= l.full; copies == 0 {
			return
		}
	}
	rc := recovery{pg: l.pg, interval: l.interval, todo: j, targets: copies}
	if t.kept == 0 {
		r.recoverEmpty(ctx, t, rc, out)
		return
	}
	src, clean := -1, false
	for s, m := range e.Members {
		down := m.Mark != MarkUp
		if s >= maxMembers || down && (t.full&(1<<s) == 0 || l.fullGone&(1<<s) != 0 || r.plant.fullNoSource) || t.rotten&(1<<s) != 0 || t.targets&(1<<s) != 0 && (m.Disk != r.cfg.Disk || l.lacks(t.chunk) && !r.plant.recoverFromListed) {
			continue
		}
		clean = true
		// A down member that has not answered a read yet, or let one time out since it last did, gets one at a time,
		// however many chunks wait on it, and none after one failed until the next retry.
		if m.Disk != r.cfg.Disk && !r.reachable(m.Disk) || down && (l.reading|l.silent)&^(l.downReplied&^l.overdue)&(1<<s) != 0 {
			continue
		}
		if better := src < 0 || t.failed&(1<<src) != 0 && t.failed&(1<<s) == 0 || t.failed&(1<<s) == 0 && (m.Disk == r.cfg.Disk || m.Mark == MarkUp && e.Members[src].Mark != MarkUp); better {
			src = s
		}
	}
	var former uint32
	formers := false
	for f, d := range l.formers {
		if !clean && t.formerLacks&(1<<f) == 0 {
			if formers = true; r.reachable(d) {
				src, former = maxMembers, d
				break
			}
		}
	}
	switch {
	case src < 0 && r.plant.clearNoSource:
		r.recoverEmpty(ctx, t, rc, out)
		return
	case !clean:
		if j, ok := slices.BinarySearchFunc(l.kept, t.chunk, func(k keptChunk, c core.ChunkID) int { return compareChunk(k.chunk, c) }); ok {
			l.kept[j].unfound = !r.plant.neverUnfound
		}
		if probe := r.unread(l, e, t); src < 0 && (probe != 0 || formers) {
			t.full |= probe
			t.wait, r.waits = true, true
		} else if src < 0 {
			t.targets = 0
			r.st.Uncover(l.pg.Pool, t.chunk)
		}
		r.releaseHeld(ctx, i, t.chunk, out)
		if src < 0 {
			return
		}
	case src < 0:
		t.wait, r.waits = true, true
		return
	}
	if rc.from = former; src < maxMembers {
		rc.from = e.Members[src].Disk
	}
	if rc.from == r.cfg.Disk && r.st.Sessions().Next == 0 {
		t.wait, r.waits = true, true
		r.askSessions(out)
		return
	}
	t.busy, rc.src = true, src
	if src < maxMembers && e.Members[src].Mark != MarkUp {
		l.reading |= 1 << src
	}
	if r.plant.coverAtRead {
		r.st.freezeCover(PoolChunk{l.pg.Pool, t.chunk})
	}
	if rc.from == r.cfg.Disk {
		rc.read = r.newReq(storeReq{kind: reqRecoverRead, pg: l.pg, chunk: t.chunk})
		r.recs = append(r.recs, rc)
		r.st.Read(ctx, Request{ID: rc.read, Pool: l.pg.Pool, Chunk: t.chunk, Len: core.ChunkSize, Recover: true}, &r.sout)
	} else {
		r.nextID++
		rc.rid, rc.source, rc.sent = core.RequestID(r.nextID), r.addr(rc.from), lease.Now(ctx)
		r.recs = append(r.recs, rc)
		rd := Read{ID: rc.rid, PG: PGFields{Epoch: r.table.Epoch, PG: l.pg, Interval: l.interval}, Chunk: t.chunk, Len: core.ChunkSize, Recover: true}
		if src == maxMembers {
			rd.HasAt, rd.At = true, t.kept
		}
		r.frame = AppendRead(r.frame[:0], &rd)
		a := core.Action{Kind: core.ActNetSend, Peer: rc.source}
		a.Msg.Len = uint16(copy(a.Msg.Body[:], r.frame))
		out.Actions = append(out.Actions, a)
	}
}

// noRoom is the disks in targets, by place in e's members, that would not still hold their log
// reserve plus (1 + k) × the grants outstanding on their pools free after one more chunk, counting
// the copies in flight to each at a chunk each and its live blocks as last reported, which a member
// sums afresh for each recovery write it acknowledges: copying stops short of the room the grants
// promised, whatever the leader saw when it granted them. A disk whose size the replica has not
// learned has no room until it does, and one that refused a recovery write for room has none for
// fillHeld after: the count leaves out its log's own segments, and the refusal ends the interval,
// so copying again at once would take a new interval at every round trip. A chunk a client write
// waits on is copied regardless, since stopping it would hold that write.
func (r *Replica) noRoom(ctx *core.Context, e *PGEntry, targets uint8) uint8 {
	no := r.roomRefused(ctx, e, targets)
	for s, m := range e.Members {
		d := r.disk(m.Disk)
		if s >= maxMembers || targets&(1<<s) == 0 {
			continue
		}
		if d.blocks == 0 {
			no |= 1 << s
			continue
		}
		live := r.copyFill(ctx, m.Disk)
		if live+d.reserve+(r.copyingTo(m.Disk, true)+1)*core.BlocksPerChunk+(1+ReuseBudget)*r.grantsOn(m.Disk) > d.blocks {
			no |= 1 << s
		}
	}
	return no
}

// roomRefused is the disks in targets, by place in e's members, that refused a recovery write for
// want of room within fillHeld.
func (r *Replica) roomRefused(ctx *core.Context, e *PGEntry, targets uint8) uint8 {
	var no uint8
	for s, m := range e.Members {
		if d := r.disk(m.Disk); s < maxMembers && targets&(1<<s) != 0 && d.noSpace != 0 && ctx.Now-min(d.noSpace, ctx.Now) < fillHeld {
			no |= 1 << s
		}
	}
	return no
}

// leavingAt is the places of e's leaving members.
func leavingAt(e *PGEntry) uint8 {
	var lv uint8
	for s, m := range e.Members {
		if s < maxMembers && m.Leaving {
			lv |= 1 << s
		}
	}
	return lv
}

// copyFill is the live blocks recovery counts disk at: this disk's summed now, a member's as it last
// reported them but no lower than the fresh sum of its last recovery acknowledgment within fillEvery,
// since a client write's acknowledgment after it can carry a sum up to fillEvery old.
func (r *Replica) copyFill(ctx *core.Context, disk uint32) uint64 {
	if disk == r.cfg.Disk {
		return r.freshFill(ctx)
	}
	d := r.disk(disk)
	if d.copiedAt != 0 && ctx.Now-d.copiedAt < fillEvery {
		return max(d.live, d.copied)
	}
	return d.live
}

// roomFreed lets the leads a target without room stopped look for copies again.
func (r *Replica) roomFreed() {
	for i := range r.leads {
		r.leads[i].roomless, r.leads[i].full, r.leads[i].dry = false, 0, false
	}
}

// copyingTo is how many recoveries under way write to disk; with reading false, leaving out the reads out to a member
// that let one time out, which may never answer.
func (r *Replica) copyingTo(disk uint32, reading bool) uint64 {
	var n uint64
	for _, rc := range r.recs {
		i := r.lead(rc.pg)
		if i < 0 || r.leads[i].interval != rc.interval || !reading && rc.rid != 0 && r.leads[i].overdue&(1<<rc.src) != 0 {
			continue
		}
		_, e := r.table.entry(rc.pg)
		if e == nil {
			continue
		}
		if s := slices.IndexFunc(e.Members, func(m Member) bool { return m.Disk == disk }); s >= 0 && s < maxMembers && rc.targets&(1<<s) != 0 {
			n++
		}
	}
	return n
}

// copyingOnto is the places of e's members whose disks a recovery under way writes to.
func (r *Replica) copyingOnto(e *PGEntry) uint8 {
	if len(r.recs) == 0 {
		return 0
	}
	var busy uint8
	for s, m := range e.Members {
		if s < maxMembers && r.copyingTo(m.Disk, false) > 0 {
			busy |= 1 << s
		}
	}
	return busy
}

// grantsOn is the grants outstanding on the pools with a member slot on disk.
func (r *Replica) grantsOn(disk uint32) uint64 {
	var g uint64
	for _, p := range r.pools {
		if _, ok := slices.BinarySearchFunc(r.slots, diskSlots{pool: p.id, disk: disk}, compareSlots); ok {
			g += p.grants
		}
	}
	return g
}

// SetDisk records a disk's size and its log's reserve in blocks, as the leader last heard them from the disk's node; a size of 0, not yet reported to that leader, changes nothing.
func (r *Replica) SetDisk(disk uint32, blocks, reserve uint64) {
	d := r.disk(disk)
	if blocks == 0 || d.blocks == blocks && d.reserve == reserve {
		return
	}
	d.blocks, d.reserve = blocks, reserve
	r.roomFreed()
}

// noteFill records the live blocks a member acknowledged a write with, and when, for a recovery write, which the member sums afresh.
func (r *Replica) noteFill(ctx *core.Context, disk uint32, fill uint64, recover bool) {
	d := r.disk(disk)
	if fill < d.live {
		r.roomFreed()
	}
	d.live, d.ackedAt, d.ackedRaw = fill, max(ctx.Now, 1), ctx.Raw
	if recover {
		d.copied, d.copiedAt = fill, max(ctx.Now, 1)
	}
}

// fillHeld is how long the live blocks a member acknowledged a write with outrank a lower fill its
// heartbeat relays, which can be older: longer than the oldest fill the leader passes on
// (meta.FillFresh), with the sum's 100 ms and the messages' delays. The leader cuts at FillFresh on
// the faster of its clocks and the replica holds until both of its own show fillHeld, so a slew
// only shortens the one or lengthens the other, and with either raw clock up to 4% off, 1.6 s is
// left for the heartbeat's and the answer's transit. A fill relayed lower within it, if taken,
// would restart copies it stopped, every answer.
const fillHeld = core.Tick(4_000_000)

// MemberFill records the live blocks a member disk reported on its heartbeat, as the leader relays
// them, but no lower than it acknowledged a write with until both clocks show fillHeld since.
func (r *Replica) MemberFill(ctx *core.Context, disk uint32, live uint64) {
	d := r.disk(disk)
	if d.ackedAt != 0 && (ctx.Now-min(d.ackedAt, ctx.Now) < fillHeld || ctx.Raw-min(d.ackedRaw, ctx.Raw) < fillHeld) {
		live = max(live, d.live)
	}
	if live < d.live {
		r.roomFreed()
	}
	d.live = live
}

// SetPool records a pool's settings; a pool never set takes each disk's default write_limit.
func (r *Replica) SetPool(id core.PoolID, p Pool) { r.pool(id).pool = p }

// SetGrants records the space grants outstanding on a pool, in blocks, as the leader's answer to a node's report carries them.
func (r *Replica) SetGrants(id core.PoolID, blocks uint64) {
	p := r.pool(id)
	if blocks < p.grants {
		r.roomFreed()
	}
	p.grants = blocks
}

// GrantsAsOf records that the grants and pool settings a leader's answer to a node's report
// carries are as of its committed table at epoch, and reports whether to take them: not from an
// answer older than one taken. A lead copies no chunk that no client write waits on until it holds
// grants as of the table it learned its interval from, since from that table on the leader
// raises no grant of the pool while the PG may copy, and its answer counts every grant raised
// before.
func (r *Replica) GrantsAsOf(epoch uint64) bool {
	if epoch < r.grantsAsOf {
		return false
	}
	if epoch > r.grantsAsOf {
		r.grantsAsOf = epoch
		r.roomFreed()
	}
	return true
}

// recoverEmpty orders a recovery write of an image with every block a hole, which needs no source,
// its block from the pool's reserve too (RecoveryReserve).
func (r *Replica) recoverEmpty(ctx *core.Context, t *recoverChunk, rc recovery, out *ReplicaOutput) {
	buf, err := ctx.Pool.AllocReserved(core.BlockSize)
	if err != nil {
		t.wait, r.waits = true, true
		return
	}
	var m blockMap
	for w := range m.holes {
		m.holes[w] = ^uint64(0)
	}
	m.put(ctx.Pool.Bytes(buf))
	t.busy = true
	r.recs = append(r.recs, rc)
	r.orderRecovery(ctx, len(r.recs)-1, buf, out)
}

// unread is the members down in e, by place, that chunk t's recovery has not counted as members down for a full log
// yet, none a read took out for the interval (fullGone). A member's store answers such a read missing unless its log
// is full, so only a full member serves it.
func (r *Replica) unread(l *lead, e *PGEntry, t *recoverChunk) uint8 {
	var probe uint8
	for s, m := range e.Members {
		if s < maxMembers && m.Mark == MarkDown && (t.full|l.fullGone)&(1<<s) == 0 && !r.plant.fullOnlyAtDecision && !r.plant.fullNoSource {
			probe |= 1 << s
		}
	}
	return probe
}

// recoveryRead takes the image recovery k read, in buf, or its failure: the chunk is tried again
// at the next retry, without the source if its image failed its checksum (rotten). A chunk the lead
// left unfound is found once a read of it succeeds, from a member down for a full log or a former.
func (r *Replica) recoveryRead(ctx *core.Context, k int, buf core.IOBuf, ok, rotten bool, out *ReplicaOutput) {
	if rc := r.recs[k]; r.lead(rc.pg) >= 0 && r.leads[r.lead(rc.pg)].interval == rc.interval {
		l := &r.leads[r.lead(rc.pg)]
		l.reading &^= 1 << rc.src
		t := &l.todo[rc.todo]
		if j, found := slices.BinarySearchFunc(l.kept, t.chunk, func(k keptChunk, c core.ChunkID) int { return compareChunk(k.chunk, c) }); ok && found && l.kept[j].unfound {
			l.kept[j].unfound = false
			out.note(trace.OutFullRead, t.chunk.Hash(), uint64(rc.from), 0, 0, 0)
		}
	}
	if !ok {
		freeBuf(ctx, buf)
		rc := r.recs[k]
		r.endRecovery(k, false)
		if i := r.lead(rc.pg); i >= 0 && r.leads[i].interval == rc.interval {
			l := &r.leads[i]
			if _, e := r.table.entry(rc.pg); e != nil && rc.src < len(e.Members) && e.Members[rc.src].Mark != MarkUp {
				l.silent |= 1 << rc.src
			}
			t := &l.todo[rc.todo]
			t.wait, t.failed, r.waits = true, t.failed|1<<rc.src, true
			if rotten {
				t.rotten |= 1 << rc.src
				if f := slices.Index(l.formers, rc.from); rc.src == maxMembers && f >= 0 {
					t.formerLacks |= 1 << f
				}
			}
		}
		return
	}
	r.orderRecovery(ctx, k, buf, out)
}

func (r *Replica) sessionWaits() int {
	n := 0
	for _, p := range r.parked {
		if p.ask != 0 {
			n++
		}
	}
	return n
}

// askSessions asks for a session table for a recovery read of the store's own, which waits until
// the store holds one.
func (r *Replica) askSessions(out *ReplicaOutput) {
	if !r.wantSessions {
		r.sessionAsk++
	}
	r.wantSessions, out.FetchSessions = true, r.sessionAsk
}

// askFloor asks for a session table while the store's is older than its session floor, which
// refuses every client write it would order, numbering anew the first ask since the floor rose.
func (r *Replica) askFloor(out *ReplicaOutput) {
	f := &r.st.sessionFloor
	if r.st.fence.Version >= f.version {
		return
	}
	if f.ask == 0 {
		r.sessionAsk++
		f.ask = r.sessionAsk
	}
	r.wantSessions, out.FetchSessions = true, r.sessionAsk
}

// SetSessions hands the replica session table t, which its store applies if newer, and takes again
// the writes that waited for it. answers is the FetchSessions t was read after, 0 for a table sent
// unasked: a write that waited since that ask or before is refused if its session is still newer than
// the store's table, since it was never handed out. A store holding no table takes only an answer: it
// may have lost a session floor with its memory, and a push can be older than that floor.
func (r *Replica) SetSessions(ctx *core.Context, t SessionTable, answers uint64, out *ReplicaOutput) {
	if answers == 0 && r.st.fence.Next == 0 {
		return
	}
	r.setSessions(t, answers)
	r.wantSessions = false
	r.unpark(ctx, out)
	r.armRetry(ctx, out)
	r.drain(ctx, out)
}

// setSessions hands the store session table t, read after FetchSessions answers, which it notes as
// answered. One that answers an ask made since the session floor rose and is still older shows the
// floor names a version the control plane never committed, as a corrupt copy's head can: the floor
// drops to the store's table.
func (r *Replica) setSessions(t SessionTable, answers uint64) {
	r.st.SetSessions(t)
	r.answered = max(r.answered, answers)
	if f := &r.st.sessionFloor; f.ask != 0 && answers >= f.ask {
		f.version, f.ask = min(f.version, r.st.fence.Version), 0
	}
}

// retryReads lets the chunks whose reads failed, and the leads a target without room stopped, be tried again, and then
// fails the reads past recoverReadTimeout, whose chunks wait for the next retry.
func (r *Replica) retryReads(ctx *core.Context, out *ReplicaOutput) {
	r.roomFreed()
	if r.waits {
		r.waits = false
		for i := range r.leads {
			r.leads[i].silent = 0
			for j := range r.leads[i].todo {
				r.leads[i].todo[j].wait = false
			}
		}
	}
	r.recoverOverdue(ctx, out)
}

// recoveryAsked serves a recovery read from the PG's primary in the PG's current interval, if this
// disk is a member of it or the read names a version: the chunk's live image as a recovery buffer, with the version it
// maps, or the named one's when its gated versions hold that whole as the newest, StatusMissing while the
// chunk is on this disk's missing list or the disk is down in it with a log that is not full or a version logged above
// the mapped one, gated, as its peering reply would count it, or StatusUnfound if the image fails its checksum. A disk formatted again at a member's loop answers no read
// for the member's old disk ID. It reports whether it parked the read for a newer table.
func (r *Replica) recoveryAsked(ctx *core.Context, ev *core.Event, rd *Read, out *ReplicaOutput) (parked bool) {
	_, e, wait := r.namedFor(rd.PG, rd.Chunk)
	if wait {
		r.park(ctx, ev, rd.PG.Epoch, out)
		return true
	}
	ok := e != nil && r.lead(rd.PG.PG) < 0 && rd.PG.Interval == e.Interval && (r.plant.readOldDisk || rd.HasAt || slices.ContainsFunc(e.Members, func(m Member) bool { return m.Disk == r.cfg.Disk }))
	if ok {
		d, has := e.primary()
		ok = has && r.addr(d) == ev.Peer
	}
	if !ok {
		rp := r.refusal(rd.PG.PG)
		rp.Kind = KindReadReply
		r.answer(ctx, ev.Peer, rd.ID, &rp, core.NoBuf, out)
		return false
	}
	if r.st.Sessions().Next == 0 && r.parkSessions(ctx, ev, PoolChunk{rd.PG.PG.Pool, rd.Chunk}, 0, out) {
		return true
	}
	if ix := r.st.Index(); ix == nil || listedIn(ix, rd.PG.PG.Pool, rd.Chunk) != 0 || downIn(e, r.cfg.Disk) && (!r.st.Full() || r.st.LoggedAbove(rd.PG.PG.Pool, rd.Chunk)) {
		rp := Response{Kind: KindReadReply, Status: StatusMissing}
		r.answer(ctx, ev.Peer, rd.ID, &rp, core.NoBuf, out)
		return false
	}
	out.note(trace.OutRecoverRead, rd.Chunk.Hash(), uint64(rd.PG.Interval), 0, 0, 0)
	id := r.newReq(storeReq{kind: reqRead, peer: ev.Peer, msgID: rd.ID, pg: rd.PG.PG, chunk: rd.Chunk, recover: true})
	r.st.Read(ctx, Request{ID: id, Pool: rd.PG.PG.Pool, Chunk: rd.Chunk, Len: core.ChunkSize, Recover: true, HasVer: rd.HasAt && !r.plant.formerGatedNoSource, Ver: rd.At}, &r.sout)
	return false
}

func listedIn(ix *Index, pool core.PoolID, c core.ChunkID) uint32 {
	x, _ := ix.Chunk(pool, c)
	return x.ListedIn
}

// recoveryWritten takes the store's answer to a recovery write: mapped, its chunk is recovered;
// failed, even before the store logged any of it, the interval ends, since the store no longer
// tracks what the interval covered in the chunk.
func (r *Replica) recoveryWritten(ctx *core.Context, q storeReq, rp Reply, out *ReplicaOutput) {
	if i := r.versionOf(rp.ID); i >= 0 {
		r.vers[i].done = true
		r.release(ctx, i)
	}
	if rp.Err != nil {
		freeBuf(ctx, rp.Buf)
		if k := slices.IndexFunc(r.recs, func(rc recovery) bool { return rc.req == rp.ID }); k >= 0 {
			if i := r.lead(r.recs[k].pg); i >= 0 {
				r.leads[i].asking = true
			}
		}
	}
	if rp.Err == nil {
		out.note(trace.OutRecovered, q.chunk.Hash(), rp.Version, uint64(q.source), uint64(q.interval), 0)
	}
	r.recoveryDone(ctx, rp.ID, rp.Err == nil, out)
}

// orderRecovery hands the store recovery k's write of image buf, which the store orders under the
// version of the interval's last write of the chunk before it, or the kept version, leaving out what
// those writes cover, and the primary then sends to the members that list the chunk alone. The
// primary logs the image only if it lacks the chunk itself.
func (r *Replica) orderRecovery(ctx *core.Context, k int, buf core.IOBuf, out *ReplicaOutput) {
	rc := &r.recs[k]
	i := r.lead(rc.pg)
	if i < 0 || r.leads[i].interval != rc.interval || !r.leads[i].active || r.leads[i].asking {
		freeBuf(ctx, buf)
		r.endRecovery(k, false)
		return
	}
	l := &r.leads[i]
	p, e := r.table.entry(rc.pg)
	t := &l.todo[rc.todo]
	self := slices.IndexFunc(e.Members, func(m Member) bool { return m.Disk == r.cfg.Disk })
	rc.read, rc.rid = 0, 0
	rc.req = r.newReq(storeReq{kind: reqRecover, pg: rc.pg, chunk: t.chunk, source: rc.from, interval: rc.interval})
	u := Update{Kind: KindRecover, PG: PGFields{Epoch: r.table.Epoch, PG: rc.pg, Interval: rc.interval}, Chunk: t.chunk, Len: core.ChunkSize, Source: rc.from}
	r.vers = append(r.vers, version{req: rc.req, epoch: r.table.Epoch, interval: rc.interval, u: u, recover: true})
	out.note(trace.OutRecoverOrder, t.chunk.Hash(), uint64(rc.from), uint64(rc.interval), 0, 0)
	r.st.Write(ctx, Request{ID: rc.req, Pool: rc.pg.Pool, Chunk: t.chunk, Len: core.ChunkSize, Buf: buf, Interval: rc.interval, Gated: true, Recover: true, Ver: t.kept, PGs: uint32(len(p.PGs)),
		Relay: self < 0 || rc.targets&(1<<self) == 0}, &r.sout)
}

// recoveryTarget reports whether recovery write v goes to disk: a member that lacks its chunk.
func (r *Replica) recoveryTarget(v *version, disk uint32) bool {
	k := slices.IndexFunc(r.recs, func(rc recovery) bool { return rc.req == v.req })
	if k < 0 {
		return false
	}
	rc := &r.recs[k]
	i := r.lead(rc.pg)
	if i < 0 {
		return false
	}
	_, e := r.table.entry(rc.pg)
	s := slices.IndexFunc(e.Members, func(m Member) bool { return m.Disk == disk })
	return s >= 0 && s < maxMembers && rc.targets&(1<<s) != 0
}

// listedIn is the interval whose peering listed chunk c of pool on this disk, 0 for none.
func (r *Replica) listedIn(pool core.PoolID, c core.ChunkID) uint32 {
	if r.st.Index() == nil {
		return 0
	}
	return listedIn(r.st.Index(), pool, c)
}

// recoveryDone ends the recovery whose write is store request req: once mapped, the chunk's members
// no longer lack it, and the client writes held on it go ahead.
func (r *Replica) recoveryDone(ctx *core.Context, req uint64, ok bool, out *ReplicaOutput) {
	k := slices.IndexFunc(r.recs, func(rc recovery) bool { return rc.req == req })
	if k < 0 {
		return
	}
	rc := r.recs[k]
	r.endRecovery(k, ok)
	if i := r.lead(rc.pg); ok && i >= 0 {
		r.releaseHeld(ctx, i, r.leads[i].todo[rc.todo].chunk, out)
	}
}

// endRecovery drops recovery k: done, its chunk's members lack it no longer; failed before its
// write was ordered, the chunk is tried again. A write that fails ends its interval, and the store
// no longer tracks what the interval covered in the chunk, so the chunk stays listed until the next
// interval peers.
func (r *Replica) endRecovery(k int, ok bool) {
	r.roomFreed()
	rc := r.recs[k]
	r.recs = slices.Delete(r.recs, k, k+1)
	i := r.lead(rc.pg)
	if i < 0 || r.leads[i].interval != rc.interval {
		return
	}
	l := &r.leads[i]
	t := &l.todo[rc.todo]
	t.busy = false
	if !ok && rc.req != 0 {
		t.targets = 0
		return
	}
	if !ok {
		l.cursor = min(l.cursor, rc.todo)
		return
	}
	for s := range maxMembers {
		if rc.targets&(1<<s) != 0 {
			l.listed[s]--
		}
	}
	if t.targets &^= rc.targets; t.targets != 0 {
		return
	}
	if j, found := slices.BinarySearchFunc(l.kept, t.chunk, func(k keptChunk, c core.ChunkID) int { return compareChunk(k.chunk, c) }); found {
		l.kept[j].lacking = false
	}
}

// heldMsg is a client write a lead holds: its sender, request ID and message, the interval it
// was held in and when the primary first took it.
type heldMsg struct {
	peer core.NodeID
	id   core.RequestID
	msg  core.Msg
	hold uint32
	at   core.Tick
}

// retake takes held write h again as just received, keeping when the primary first took it.
func (r *Replica) retake(ctx *core.Context, h heldMsg, out *ReplicaOutput) {
	ev := core.Event{Kind: core.EvNetRecv, Peer: h.peer, Msg: h.msg}
	was := r.takenAt
	r.takenAt = h.at
	r.recv(ctx, &ev, out)
	r.takenAt = was
}

// releaseHeld orders again the client writes lead i holds on chunk c, which waited for the
// primary to hold its kept version.
func (r *Replica) releaseHeld(ctx *core.Context, i int, c core.ChunkID, out *ReplicaOutput) {
	l := &r.leads[i]
	r.released = r.released[:0]
	l.held = slices.DeleteFunc(l.held, func(h heldMsg) bool {
		frame, data := Frame(ctx.Pool, &h.msg)
		var u Update
		if DecodeUpdate(frame, data, &u) != nil || u.Chunk != c {
			return false
		}
		r.released = append(r.released, h)
		return true
	})
	was := r.replaying
	r.replaying = true
	for _, h := range r.released {
		r.retake(ctx, h, out)
	}
	r.replaying = was
}

// refuseHeldFor answers StatusNoSpace to the client writes lead i holds on chunk c, whose copy a
// target refused for want of room: copying again at once would end another interval.
func (r *Replica) refuseHeldFor(ctx *core.Context, i int, c core.ChunkID, out *ReplicaOutput) {
	l := &r.leads[i]
	l.held = slices.DeleteFunc(l.held, func(h heldMsg) bool {
		frame, data := Frame(ctx.Pool, &h.msg)
		var u Update
		if DecodeUpdate(frame, data, &u) != nil || u.Chunk != c {
			return false
		}
		r.reply(ctx, h.peer, u.ID, Response{Status: StatusNoSpace}, out)
		if h.msg.Buf != core.NoBuf {
			ctx.Pool.Free(h.msg.Buf)
		}
		return true
	})
}

// recoverReply takes a member's answer to a recovery read, reporting whether it was one; it takes
// buf.
func (r *Replica) recoverReply(ctx *core.Context, peer core.NodeID, rp *Response, buf core.IOBuf, out *ReplicaOutput) bool {
	k := slices.IndexFunc(r.recs, func(rc recovery) bool { return rc.rid != 0 && rc.rid == rp.ID && rc.source == peer })
	if k < 0 {
		return false
	}
	var m blockMap
	ok := rp.Status == StatusOK && buf != core.NoBuf && decodeBlockMap(ctx.Pool.Bytes(buf), &m) == nil
	rotten := rp.Status == StatusUnfound
	rc := r.recs[k]
	if i := r.lead(rc.pg); i >= 0 && r.leads[i].interval == rc.interval {
		l := &r.leads[i]
		// A refusal from an older table or interval is a member that lags, as a read lost with its link; one at the
		// lead's own is a disk formatted again, which holds no member's data.
		lags := rp.Status == StatusRefused && (rp.Epoch != r.table.Epoch || rp.Interval != l.interval)
		if t := &l.todo[rc.todo]; t.full&(1<<rc.src) != 0 && !lags {
			l.downReplied |= 1 << rc.src
			l.overdue &^= 1 << rc.src
			if rp.Status == StatusRefused {
				l.fullGone |= 1 << rc.src
			}
			if rp.Status == StatusMissing || rp.Status == StatusRefused || ok && rp.Version != t.kept {
				ok, rotten = false, true
			}
		}
		if rc.src == maxMembers && !lags && (!ok || rp.Version != l.todo[rc.todo].kept) {
			ok, rotten = false, true
		}
	}
	r.recoveryRead(ctx, k, buf, ok, rotten, out)
	return true
}

// recoverLost fails the recovery reads asked of a peer whose connection broke.
func (r *Replica) recoverLost(ctx *core.Context, peer core.NodeID, out *ReplicaOutput) {
	for k := len(r.recs) - 1; k >= 0; k-- {
		if rc := r.recs[k]; rc.rid != 0 && rc.source == peer {
			r.recoveryRead(ctx, k, core.NoBuf, false, false, out)
		}
	}
}

// dropRecoveries drops the recoveries, lists and covers of the PGs whose interval this disk no
// longer leads in, as a table changes, and the covers of gone, the leads of pools that split: the
// next interval peers and lists again. It follows dropWaiting, whose store calls may order a
// recovery write the store held, which must find its chunk's cover.
func (r *Replica) dropRecoveries(old, gone []lead) {
	uncover := func(l lead) {
		for _, t := range l.todo {
			if t.targets != 0 {
				r.st.Uncover(l.pg.Pool, t.chunk)
			}
		}
	}
	for _, l := range old {
		if i := r.lead(l.pg); i < 0 || r.leads[i].interval != l.interval {
			uncover(l)
		}
	}
	for _, l := range gone {
		uncover(l)
	}
	r.recs = slices.DeleteFunc(r.recs, func(rc recovery) bool {
		i := r.lead(rc.pg)
		return i < 0 || r.leads[i].interval != rc.interval
	})
}

// recovered reports whether the lead's interval is recovered: it activated, and every member but a
// leaving one is up and lacks nothing.
func (r *Replica) recovered(l *lead, e *PGEntry) bool {
	if !l.active || e == nil || e.Interval != l.interval {
		return false
	}
	for s, m := range e.Members {
		if !m.Leaving && (m.Mark != MarkUp || s < maxMembers && l.listed[s] > 0) {
			return false
		}
	}
	return true
}

// reportRecovered reports each lead whose interval has recovered and is not yet recorded so in the
// table: at once the first time, and with every retry after.
func (r *Replica) reportRecovered(again bool, out *ReplicaOutput) {
	for i := range r.leads {
		l := &r.leads[i]
		_, e := r.table.entry(l.pg)
		if (again || !l.reported) && r.recovered(l, e) && !e.Recovered {
			if !l.reported {
				out.note(trace.OutReported, pgField(l.pg), uint64(l.interval), 0, 0, 0)
			}
			l.reported = true
			out.Recovered = append(out.Recovered, r.reportOf(l.pg, l.interval))
		}
	}
}

// unrecorded reports whether a lead has a recovered interval the table has not recorded, which
// RetryTimer stays armed for.
func (r *Replica) unrecorded() bool {
	return slices.ContainsFunc(r.leads, func(l lead) bool {
		_, e := r.table.entry(l.pg)
		return r.recovered(&l, e) && !e.Recovered
	})
}
