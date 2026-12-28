package chunkstore

import "slices"

const invWaitsForADisk = "no decision leaves a chunk unfound for a version no client was told of or read and no disk of the PG holds, once an up member proves it"

// waitsForADisk checks each chunk lead l's decision leaves unfound (the epoch model's property 35): once a member that vouches
// persisted the decision of the kept version's interval or a later one, holds none of it and names nothing in doubt, some client heard OK for it or could read it, or a disk the
// table names holds it. A decision up to the newest a reply names that kept the version from a copy a reply held whole may have served it and the copy
// gone since: the chunk may then wait where the replies do not prove that no such interval activated, each by a disk that was up in it and names an
// older decision (#590). A decision over a give-up, or with no reply left that lists the version for the last decision, knows too little.
func (x *epochChecks) waitsForADisk(r *Replica, l *lead) {
	_, e := r.table.entry(l.pg)
	if e == nil || l.peer == nil || !l.peer.decided || len(e.GiveUps) > 0 {
		return
	}
	var last uint32
	for i := range l.peer.replies {
		if rp := &l.peer.replies[i]; !rp.lost {
			last = max(last, rp.decided)
		}
	}
	for _, k := range l.peer.kept {
		ch := PoolChunk{l.pg.Pool, k.chunk}
		at := keptAt{ch, k.kept}
		if !k.unfound {
			if slices.ContainsFunc(l.peer.replies, func(rp peerReply) bool {
				return slices.ContainsFunc(rp.chunks, func(c ChunkPeer) bool { return c.Chunk == k.chunk && c.Whole >= k.kept })
			}) {
				if x.sourced == nil {
					x.sourced = map[keptAt][]uint32{}
				}
				x.sourced[at] = append(x.sourced[at], l.interval)
			}
			continue
		}
		if x.acked[ch] >= k.kept || x.readable[at] ||
			slices.ContainsFunc(x.sourced[at], func(i uint32) bool { return i <= last }) && !servedNobody(e, l.peer.replies, intervalOf(k.kept)+1, last) {
			continue
		}
		of := func(rp *peerReply) (c ChunkPeer) {
			if j := slices.IndexFunc(rp.chunks, func(c ChunkPeer) bool { return c.Chunk == k.chunk }); j >= 0 {
				c = rp.chunks[j]
			}
			return c
		}
		proves := func(rp peerReply) bool {
			c := of(&rp)
			return !rp.lost && rp.decided >= intervalOf(k.kept) && !c.Listed && c.Whole < k.kept && c.Doubt <= c.Whole
		}
		lists := func(rp peerReply) bool {
			c := of(&rp)
			return !rp.lost && rp.decided == last && c.Listed && c.Kept == k.kept
		}
		holds := func(m Member) bool {
			n := x.c.node(m.Disk)
			if n < 0 || x.c.reps[n] == nil || x.c.reps[n].Store().Index() == nil {
				return true
			}
			st := x.c.reps[n].Store()
			held, _ := st.Index().Chunk(ch.Pool, ch.Chunk)
			return max(held.Whole, gatedWhole(st, ch)) >= k.kept
		}
		if slices.ContainsFunc(l.peer.replies, proves) && slices.ContainsFunc(l.peer.replies, lists) && !slices.ContainsFunc(e.Members, holds) {
			x.fail(invWaitsForADisk, factsf(x.c.facts(k.chunk, []uint64{k.kept}, memberDisks(e.Members)...), "interval %d of %v leaves %v unfound at %#x", l.interval, l.pg, k.chunk, k.kept))
		}
	}
}

// servedNobody reports whether a reply proves of each interval from first to last that it never activated: from a disk that lost nothing, was up in it and names an older decision.
func servedNobody(e *PGEntry, replies []peerReply, first, last uint32) bool {
	for i := first; i <= last; i++ {
		if !slices.ContainsFunc(replies, func(rp peerReply) bool { return !rp.lost && rp.decided < i && upIn(e, rp.disk, i) }) {
			return false
		}
	}
	return true
}
