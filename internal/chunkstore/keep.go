package chunkstore

import (
	"cmp"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// giveUpPlants is the bugs planted in what peering takes of a PG given up and of a member answering lost.
type giveUpPlants struct {
	// lostHoldsZero leaves a member answering lost off the list of a chunk kept at 0, though it may hold a version of it.
	lostHoldsZero bool
	// skipPastGiveUp has peering of a PG given up skip every past interval, not only those up to the give-up.
	skipPastGiveUp bool
	// skipPastFound has it skip the activated interval whose unfound chunks were given up; giveUpKeepsActivated has the last activated interval fix older versions though it was given up; lostCopyWiped takes no candidate from a disk answering lost then.
	skipPastFound, giveUpKeepsActivated, lostCopyWiped bool
	// giveUpSkipsSilent has it wait for no disk a give-up left to hear.
	giveUpSkipsSilent bool
	// everyCopyKept leaves off the list each member that says it holds a given-up chunk's kept version, not the chosen one alone.
	everyCopyKept bool
	// copyChosenAgain chooses a given-up chunk's copy anew at each later peering, whichever members persisted the choice.
	copyChosenAgain bool
	// choiceForgotten chooses it anew where no up member holding it persisted a decision since the give-up, though another reply names one, lostKeepsChoice takes a disk answering lost for one that holds the copy chosen, givenUpForEver chooses among copies of a version written after the give-up too, and sourceForgetsChoice has a disk down for a full log or that the PG left serve recovery its copy though it knows of no choice.
	choiceForgotten, lostKeepsChoice, givenUpForEver, sourceForgetsChoice bool
}

// peerReply is a member's answer to peering: its disk, the newest interval whose decision it persisted for the PG, whether it answers lost (Peering.Lost), what it says of a restore its node stood still through (Peering.Stood), the run of its store (Peering.Run) and the number of its answer (Peering.Answer), its chunks and the versions their copies are images of (Peering.Images), and, for an up member of the interval peered, the missing list the decision gives it the chunks it persists image entries of, the part of both to send it next whether one is under way and whether that went unanswered before.
type peerReply struct {
	disk    uint32
	decided uint32
	run     uint64
	answer  uint64
	lost    bool
	stood   stood
	chunks  []ChunkPeer
	images  []ChunkVersion
	list    []ChunkVersion
	imaged  []ChunkVersion
	part    uint32
	out     bool
	late    bool
	since   core.Tick

	// saidLost is what the disk answered; lost counts one that misses a decision too, by the table peering judges the answer by (judge).
	saidLost bool
}

// vouches reports whether a reply counts as evidence for the keep rule. One answering lost does not: its log passed a record of unknown content, so it vetoes nothing, raises no interval, offers no candidate and stands for no interval it was up in, as a member peering did not reach; it still gets its list.
func vouches(r *peerReply, plant replicaPlants) bool { return !r.lost || plant.lostCounts }

// missesDecision reports that r's disk lost its record of a decision: it was up in the last interval e records active, which took every up
// member's record of its decision, and answers with an older one. Peering takes it for one answering lost: were it the only
// disk to answer for that interval, no reply would say what the decision kept, and every older version would go.
func missesDecision(e *PGEntry, r *peerReply) bool {
	return r.decided < e.Activated && upIn(e, r.disk, e.Activated)
}

// keptChunk is peering's decision on a chunk: the version it keeps, whether every up member of the interval is listed for it, so none can serve it, and whether the primary's copy may differ from the kept version's, so a merge on it waits for recovery: its index maps another version once it settled the chunk, or the decision lists the primary.
type keptChunk struct {
	chunk   core.ChunkID
	kept    uint64
	unfound bool
	lacking bool
	// unserved is set where the version, left unfound by the decision, was never served: nor is it in this interval, whatever recovery finds.
	unserved bool
}

// replyChunk is one member's report of a chunk, by its reply's index.
type replyChunk struct {
	ChunkPeer
	reply int
}

func compareChunk(a, b core.ChunkID) int {
	return cmp.Or(cmp.Compare(a.Volume, b.Volume), cmp.Compare(a.Inode, b.Inode), cmp.Compare(a.Index, b.Index))
}

func compareVersion(a, b ChunkVersion) int {
	return cmp.Or(compareChunk(a.Chunk, b.Chunk), cmp.Compare(a.Version, b.Version))
}

// names reports whether list, in chunk order as keep makes a reply's, names chunk c.
func names(list []ChunkVersion, c core.ChunkID) bool {
	_, ok := slices.BinarySearchFunc(list, c, func(v ChunkVersion, c core.ChunkID) int { return compareChunk(v.Chunk, c) })
	return ok
}

// membersIn returns the members of interval i of the PG in e: its current interval or one of the past intervals the entry lists, else none.
func membersIn(e *PGEntry, i uint32) []Member {
	if i == e.Interval {
		return e.Members
	}
	j := slices.IndexFunc(e.Past, func(p PastInterval) bool { return p.Interval == i })
	if j < 0 {
		return nil
	}
	return e.Past[j].Members
}

// upIn reports whether disk was an up member of interval i of the PG in e.
func upIn(e *PGEntry, disk, i uint32) bool {
	return slices.ContainsFunc(membersIn(e, i), func(m Member) bool { return m.Disk == disk && m.Mark == MarkUp })
}

// upAt reports whether r's disk was an up member of interval i, one a version was written in. The table lists no interval before the last activated one, whose versions are candidates only once its decision was given up: i then activated, so its up members persisted its decision, and i is no older than any a vouching reply persisted.
func upAt(e *PGEntry, r *peerReply, i uint32) bool {
	return i < e.Activated && r.decided == i || upIn(e, r.disk, i)
}

// keep is the keep rule over the replies peering of e's interval reached, appending to dst each chunk a reply names, in chunk order, and setting the list of each reply from an up member of the interval. LS, the newest interval whose decision a reached member persisted and, unless an operator gave it up (decisionGivenUp), at least e's last activated one, fixes every version below it, but for one disproved since: a member that persisted LS lists the version LS kept or, listing nothing, holds it as its newest below LS. A version of LS or later is kept unless a reached member up in its interval holds neither it nor a later version nor a listing of one, with the exceptions of keeps, and every version a kept one rests on is kept. A version in doubt counts as held: its record's block may have rotted after it was acknowledged, and the member, holding less, is listed and refilled. Members report their newest whole version, which suffices beside the version in doubt: the newest kept version is the newest whole version of some reached member, since a later interval that took writes activated, so its members persisted it and LS would be at least it, unless a member that lost it holds it in doubt while the others hold it only below a newer version; so a version in doubt is a candidate too, unless sourced finds it lost on every copy. One kept that no up member could serve gives way to the oldest later version of its interval an up member holds whole (heldAbove). A member is left off the list only if it lists nothing and holds the kept version as its newest whole one, or as its image (isImage), for which it gets an image entry. A chunk listed for a version never served (neverServed) gets an image entry at that version beside its listing, which says so. One answering lost claims version 0 of a chunk whose version it names in doubt, which is no proof that it holds none: it is listed for 0 too, or it would keep the version the decision drops.
func keep(e *PGEntry, replies []peerReply, all []replyChunk, dst []keptChunk, plant replicaPlants) ([]replyChunk, []keptChunk) {
	ls, given := e.peersFrom(), e.decisionGivenUp()
	switch {
	case given && plant.giveUpKeepsActivated:
		ls = e.Activated
	case given:
		ls = 0
	}
	given = given && !plant.lostCopyWiped
	for i := range replies {
		if vouches(&replies[i], plant) {
			ls = max(ls, replies[i].decided)
		}
	}
	all = all[:0]
	own, _ := e.primary()
	for i := range replies {
		slices.SortFunc(replies[i].images, compareVersion)
		replies[i].list, replies[i].imaged = replies[i].list[:0], replies[i].imaged[:0]
		for _, c := range replies[i].chunks {
			if plant.forgetDoubt {
				c.Doubt = 0
			}
			all = append(all, replyChunk{ChunkPeer: c, reply: i})
		}
	}
	slices.SortFunc(all, func(a, b replyChunk) int {
		return cmp.Or(compareChunk(a.Chunk, b.Chunk), cmp.Compare(a.reply, b.reply))
	})
	for lo := 0; lo < len(all); {
		hi := lo + 1
		for hi < len(all) && all[hi].Chunk == all[lo].Chunk {
			hi++
		}
		g := all[lo:hi]
		k := keepChunk(e, replies, g, ls, given, plant)
		k.kept = heldAbove(e, replies, g, k.kept, ls, own, plant)
		off := func(i int) bool {
			j := slices.IndexFunc(g, func(c replyChunk) bool { return c.reply == i })
			return j >= 0 && (leftOff(&g[j].ChunkPeer, k.kept) || isImage(&replies[i], &g[j].ChunkPeer, k.kept, replies[i].disk == own, plant))
		}
		one := chosen(e, replies, k, off, plant)
		k.unfound = k.kept != 0 && !plant.neverUnfound &&
			!hasSource(e, replies, g, func(c *replyChunk) bool { return off(c.reply) && one(c.reply) }) &&
			!slices.ContainsFunc(g, func(c replyChunk) bool {
				r := &replies[c.reply]
				return vouches(r, plant) && downIn(e, r.disk) && fullSource(&c.ChunkPeer, k.kept) && knowsChoice(e, k.chunk, k.kept, r.decided, r.lost, plant)
			})
		k.unserved = k.unfound && neverServed(e, replies, g, k.kept, ls, plant)
		dst = append(dst, k)
		for i := range replies {
			r := &replies[i]
			if !upIn(e, r.disk, e.Interval) {
				continue
			}
			cv := ChunkVersion{Chunk: k.chunk, Version: k.kept}
			j := slices.IndexFunc(g, func(c replyChunk) bool { return c.reply == i })
			switch {
			case j < 0:
				if k.kept != 0 {
					r.list = append(r.list, cv)
				}
			case off(i) && !one(i):
				r.list = append(r.list, cv)
			case leftOff(&g[j].ChunkPeer, k.kept) && !(k.kept == 0 && r.lost && g[j].Doubt != 0 && !plant.lostHoldsZero) || plant.relistNever && g[j].Whole == k.kept && g[j].Logged == k.kept || plant.noListAbove && g[j].Whole > k.kept && !g[j].Listed:
			case isImage(r, &g[j].ChunkPeer, k.kept, r.disk == own, plant):
				r.imaged = append(r.imaged, cv)
			default:
				r.list = append(r.list, cv)
			}
			if k.unserved {
				r.imaged = append(r.imaged, cv)
			}
		}
		lo = hi
	}
	return all, dst
}

// choosing is the give-up of chunk c as unfound that has e's peerings choose between the copies of version v, 0 for none:
// one of v's interval or later. Each disk that says it holds v may then miss another write under it, so two may differ under
// one version. A version written since is the same on every disk that holds it.
func choosing(e *PGEntry, c core.ChunkID, v uint64, plant replicaPlants) uint32 {
	if g := e.unfoundGivenUp(c); v != 0 && (intervalOf(v) <= g || plant.givenUpForEver) {
		return g
	}
	return 0
}

// chosen is which up members' copies of k's chunk the decision takes, of those that hold the kept version and would go off
// its list (off): each, unless e's peerings choose between them (choosing). Then a copy counts only on a disk that persisted
// the newest decision any reply names and lost no record since; while none was made since the give-up, the primary's is
// chosen, or the first holder's in member order where the primary holds none. The others are listed and refilled from it.
func chosen(e *PGEntry, replies []peerReply, k keptChunk, off func(int) bool, plant replicaPlants) func(int) bool {
	given := choosing(e, k.chunk, k.kept, plant)
	if given == 0 || plant.everyCopyKept {
		return func(int) bool { return true }
	}
	var newest uint32
	first, at := -1, len(e.Members)
	for i := range replies {
		m := slices.IndexFunc(e.Members, func(m Member) bool { return m.Disk == replies[i].disk && m.Mark == MarkUp })
		holds := m >= 0 && off(i)
		if holds || !plant.choiceForgotten {
			newest = max(newest, replies[i].decided)
		}
		if holds && m < at {
			first, at = i, m
		}
	}
	if newest <= given || plant.copyChosenAgain {
		return func(i int) bool { return i == first }
	}
	return func(i int) bool { return replies[i].decided == newest && (!replies[i].lost || plant.lostKeepsChoice) }
}

// knowsChoice reports whether a disk that e's interval does not have up may serve recovery its copy of chunk c at version v,
// by what it knows itself, as no decision lists it: the newest interval whose decision it persisted for the PG, and whether a
// lost record may have taken a list from it. Where peerings choose between copies (choosing), it persisted a decision since.
func knowsChoice(e *PGEntry, c core.ChunkID, v uint64, decided uint32, lost bool, plant replicaPlants) bool {
	g := choosing(e, c, v, plant)
	return g == 0 || decided > g && !lost || plant.sourceForgetsChoice
}

// knowsChoice is knowsChoice of this disk's copy of the chunk rd asks for, at the version it names or else the one mapped.
func (r *Replica) knowsChoice(e *PGEntry, ix *Index, rd *Read) bool {
	pg, v := rd.PG.PG, rd.At
	if !rd.HasAt {
		ch, _ := ix.Chunk(pg.Pool, rd.Chunk)
		v = ch.Version
	}
	if choosing(e, rd.Chunk, v, r.plant) == 0 {
		return true
	}
	pgs := uint32(len(r.table.pool(pg.Pool).PGs))
	return knowsChoice(e, rd.Chunk, v, r.st.Decided(pg.Pool, pg.Index, pgs), r.st.LostPG(pg.Pool, pg.Index, pgs), r.plant)
}

// clean reports whether a member holds version v as its newest, logged nothing later and lists nothing.
func clean(c *ChunkPeer, v uint64) bool { return c.Whole == v && c.Logged == v && !c.Listed }

// leftOff reports whether a decision keeping v leaves a member off its list: it holds v as its newest whole version and
// lists nothing. What it logged above v it holds in part and gated, as replay gates a crash's and the store a failed
// write's, and drops as it settles the decision, so it holds v clean and is a source of it.
func leftOff(c *ChunkPeer, v uint64) bool { return c.Whole == v && !c.Listed }

// isImage reports whether a member's copy of c is the image of v: it lists nothing, and holds v once it settles away the
// versions above v it never mapped. Left off the list, it persists an image entry, which settles it at v. With
// forgetImage the primary's copy is none, with listImageHolder another member's; with imageOverDroppedRecovery the
// primary's is any version's that it lists nothing of.
func isImage(r *peerReply, c *ChunkPeer, v uint64, primary bool, plant replicaPlants) bool {
	if primary && plant.imageOverDroppedRecovery {
		return !c.Listed
	}
	if c.Listed || primary && plant.forgetImage || !primary && plant.listImageHolder {
		return false
	}
	_, ok := slices.BinarySearchFunc(r.images, ChunkVersion{Chunk: c.Chunk, Version: v}, compareVersion)
	return ok
}

// fullSource reports whether a member down for a full log can serve chunk c's kept version v: it holds v clean and says
// its log is full. It settled nothing of the decision, so it serves v only as it holds it now.
func fullSource(c *ChunkPeer, v uint64) bool { return c.Full && clean(c, v) }

// fullSources marks, for each chunk of the lead's todo, the members down for a full log that replied holding its kept
// version clean, and sets the lead's formers.
func (r *Replica) fullSources(l *lead, pr *peering, e *PGEntry) {
	l.downReplied, l.fullGone, l.reading, l.silent, l.overdue = 0, 0, 0, 0, 0
	l.formers = l.formers[:0]
	if !r.plant.formerNoSource {
		left := r.leftBy(e)
		l.formers = append(l.formers, left[:min(len(left), maxFormers)]...)
	}
	for _, rp := range pr.replies {
		s := slices.IndexFunc(e.Members, func(m Member) bool { return m.Disk == rp.disk })
		if s < 0 || s >= maxMembers || e.Members[s].Mark != MarkDown {
			continue
		}
		l.downReplied |= 1 << s
		for i := range rp.chunks {
			c := &rp.chunks[i]
			if j, ok := slices.BinarySearchFunc(l.todo, c.Chunk, func(t recoverChunk, c core.ChunkID) int { return compareChunk(t.chunk, c) }); ok && fullSource(c, l.todo[j].kept) {
				l.todo[j].full |= 1 << s
			}
		}
	}
}

// downIn reports whether disk is a member of e's interval marked down.
func downIn(e *PGEntry, disk uint32) bool {
	return slices.ContainsFunc(e.Members, func(m Member) bool { return m.Disk == disk && m.Mark == MarkDown })
}

// hasSource reports whether an up member of e's interval reports source, so recovery can read it. A disk outside the interval does not count: peering reaches it, recovery does not.
func hasSource(e *PGEntry, replies []peerReply, g []replyChunk, source func(*replyChunk) bool) bool {
	return slices.ContainsFunc(g, func(c replyChunk) bool {
		return source(&c) && upIn(e, replies[c.reply].disk, e.Interval)
	})
}

// copies counts the copies of chunk c's kept version e's interval can prove from the lists on replies: its up members a list leaves off, which hold that version, or its image, and can be its source, and its members in maintenance, which count toward min_live as they do when a write commits.
func copies(e *PGEntry, replies []peerReply, c core.ChunkID) int {
	n := 0
	for _, m := range e.Members {
		j := slices.IndexFunc(replies, func(p peerReply) bool { return p.disk == m.Disk })
		if m.Mark == MarkMaint || m.Mark == MarkUp && j >= 0 && !names(replies[j].list, c) {
			n++
		}
	}
	return n
}

// keepChunk is the version the keep rule keeps of the chunk of g, before heldAbove. With given, the decision that fixed the older versions was given up, so no disk need say what a reply answering lost cannot prove: its versions are candidates too, which a reply that vouches can veto. One it holds only in doubt is kept with no source, unfound rather than zeros.
func keepChunk(e *PGEntry, replies []peerReply, g []replyChunk, ls uint32, given bool, plant replicaPlants) keptChunk {
	k := keptChunk{chunk: g[0].Chunk}
	own := plant.ownInterval
	for _, c := range g {
		switch {
		case own || replies[c.reply].decided != ls || !vouches(&replies[c.reply], plant):
		case c.Listed:
			k.kept = max(k.kept, c.Kept)
		case intervalOf(c.Whole) < ls:
			k.kept = max(k.kept, c.Whole)
		}
	}
	if v, ok := disproved(e, replies, g, k.kept, ls, plant); ok {
		k.kept = v
	}
	for _, c := range g {
		if !vouches(&replies[c.reply], plant) && !given {
			continue
		}
		for _, v := range [2]uint64{c.Whole, c.Doubt} {
			if v > k.kept && (own || intervalOf(v) >= ls) && (v == c.Whole || sourced(e, replies, g, v, plant)) && keeps(e, replies, g, v, plant) {
				k.kept = v
			}
		}
	}
	return k
}

// heldAbove is the version peering keeps in place of v, which no up member of e's interval could serve: recovery would find
// it only once the disk holding it is up, though an up member may hold it below a later version it mapped. The oldest
// version of v's interval above it that an up member holds whole, listing nothing, is kept then: it rests on v, so its
// holder is a source. No client heard OK for it, but keeping a later version than any acknowledged is safe, as peering does
// when the disk that lacks it does not answer, and a member lacking it is listed and refilled. Where no up member holds
// one, v stays if a reply holds it whole; if none does, as when the member that held it lost its last record to rot, the
// oldest one any reply holds takes its place. v itself if there is none, or if v is below LS, which fixed it. A
// version that may be, or rest on, a punch a metadata restore ended takes no version's place that a reply holds: it would
// free what the restore brought back. Its holder says so by not naming it as an image (withholdEnded), which it knows of the
// interval it last decided, and one that stood still by its doubt (doubted), all that a build from before withholdEnded
// says. An image counts unplanted: the image plants list or skip a holder the decision should take as v's image.
func heldAbove(e *PGEntry, replies []peerReply, g []replyChunk, v uint64, ls uint32, own uint32, plant replicaPlants) uint64 {
	if v == 0 || intervalOf(v) < ls {
		return v
	}
	held := false
	var near, above uint64
	for _, c := range g {
		r := &replies[c.reply]
		up, counts := upIn(e, r.disk, e.Interval), vouches(r, plant)
		if up && (leftOff(&c.ChunkPeer, v) || isImage(r, &c.ChunkPeer, v, r.disk == own, replicaPlants{})) {
			return v
		}
		held = held || counts && c.Whole == v
		if !counts || c.Whole <= v || intervalOf(c.Whole) != intervalOf(v) || doubted(replies, c.Whole) && !plant.heldAboveEnded {
			continue
		}
		if above == 0 || c.Whole < above {
			above = c.Whole
		}
		if up && (r.decided == intervalOf(c.Whole) && isImage(r, &c.ChunkPeer, c.Whole, false, replicaPlants{}) || plant.heldAboveEnded) && (near == 0 || c.Whole < near) {
			near = c.Whole
		}
	}
	switch {
	case held && plant.downHolderKeeps || !held && plant.keepBelowHeld:
		return v
	case near != 0:
		return near
	case !held && above != 0:
		return above
	}
	return v
}

// sourced reports whether a version in doubt is a candidate: a reply of the chunk's group holds v or later whole, or a
// member up in v's interval was not reached and may. One every member up in its interval answered for without holding
// it whole, as a crash tearing it on every member leaves it, is dropped rather than kept with no source; one a member
// down at peering may hold is kept, unfound until that member answers.
func sourced(e *PGEntry, replies []peerReply, g []replyChunk, v uint64, plant replicaPlants) bool {
	if slices.ContainsFunc(g, func(c replyChunk) bool { return c.Whole >= v && vouches(&replies[c.reply], plant) }) {
		return true
	}
	if plant.doubtReachedOnly {
		return false
	}
	return intervalOf(v) < e.Activated || slices.ContainsFunc(membersIn(e, intervalOf(v)), func(m Member) bool {
		return m.Mark == MarkUp && !slices.ContainsFunc(replies, func(r peerReply) bool { return r.disk == m.Disk && vouches(&r, plant) })
	})
}

// keeps reports whether peering keeps v: every reached member up in its interval holds v or later, whole or listed. A member lacking it gives way when dropping v would leave a source listing the chunk: when an up member of e's interval holds v clean and the one lacking it lists the chunk or, up in e's interval, logged part of a version above its newest whole one, its say worth no more than the part, or when every up member of e's interval holds v, one of them it or a later version whole, so the one lacking it is a disk recovery cannot read. A version they all hold only in doubt goes: the one lacking it proves no client heard OK for it. Nor does one that logged nothing of it, so nobody was answered, give way to a version left in doubt by a restore a disk's node stood still through (doubted).
func keeps(e *PGEntry, replies []peerReply, g []replyChunk, v uint64, plant replicaPlants) bool {
	lister, other, unlogged := false, false, false
	for i, r := range replies {
		if vouches(&r, plant) && upAt(e, &replies[i], intervalOf(v)) && !holds(g, i, v) {
			unlogged = unlogged || !logged(g, i, v)
			if lists(g, i) || upIn(e, r.disk, e.Interval) && torn(g, i) {
				lister = true
			} else {
				other = true
			}
		}
	}
	if !lister && !other {
		return true
	}
	if unlogged && doubted(replies, v) && !plant.stoodUnheld {
		return false
	}
	if !other && !plant.listerVetoes && (plant.giveWayUnclean || hasSource(e, replies, g, func(c *replyChunk) bool { return clean(&c.ChunkPeer, v) })) {
		return true
	}
	if plant.keepPastMember {
		return false
	}
	for i, r := range replies {
		if vouches(&r, plant) && upIn(e, r.disk, e.Interval) && !holds(g, i, v) {
			return false
		}
	}
	return plant.keepDoubted || slices.ContainsFunc(g, func(c replyChunk) bool {
		return c.Whole >= v && vouches(&replies[c.reply], plant) && upIn(e, replies[c.reply].disk, e.Interval)
	})
}

// holds reports whether reply i of the chunk's group holds v or later, whole, listed or in doubt.
func holds(g []replyChunk, i int, v uint64) bool {
	j := slices.IndexFunc(g, func(c replyChunk) bool { return c.reply == i })
	return j >= 0 && (g[j].Whole >= v || g[j].Listed && g[j].Kept >= v || g[j].Doubt >= v)
}

// logged reports whether reply i of the chunk's group logged a record of v or later.
func logged(g []replyChunk, i int, v uint64) bool {
	return slices.ContainsFunc(g, func(c replyChunk) bool { return c.reply == i && c.Logged >= v })
}

// lists reports whether reply i of the chunk's group lists it.
func lists(g []replyChunk, i int) bool {
	return slices.ContainsFunc(g, func(c replyChunk) bool { return c.reply == i && c.Listed })
}

// torn reports whether reply i of the chunk's group logged part of a version above its newest whole one and lists nothing.
func torn(g []replyChunk, i int) bool {
	return slices.ContainsFunc(g, func(c replyChunk) bool { return c.reply == i && !c.Listed && c.Logged > c.Whole })
}

func intervalOf(v uint64) uint32 { return uint32(v >> 32) }
