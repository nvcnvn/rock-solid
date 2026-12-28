package chunkstore

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// unservedPlants are the bugs planted in what peering does with a version it kept unfound and never served.
type unservedPlants struct {
	// keptInDoubtForGood has the decision that kept such a version fix it like any other.
	keptInDoubtForGood bool
	// dropsUnproved drops it at the next decision with no disk that proves it unacknowledged, dropsServed drops any version the last
	// decision fixed that a disk so proves, though it may have been served.
	dropsUnproved, dropsServed bool
	// idleUnheard has peering ignore the disks that prove that an interval never activated (neverActivated), anyProvesIdle takes one that was not
	// up in it for such a disk, oneProvesIdle the newest interval so proved for those before it, givenUpSaysNever what a give-up covers.
	idleUnheard, anyProvesIdle, oneProvesIdle, givenUpSaysNever bool
	// unrecordedIsNever takes an interval that no table records active for one that never was.
	unrecordedIsNever bool
	// doubterProves takes the word of a disk that names an older version in doubt.
	doubterProves bool
	// servesUnproved has the primary serve its own copy of it in the interval that kept it so, servesRecopied once every up member has one.
	servesUnproved, servesRecopied bool
}

// neverServed reports whether version v, which e's peering over replies keeps with no source, was never served to a client: no
// interval activated since v's own (neverActivated), or the decision of LS that fixed v said the same of it, on the listing of a member that
// persisted it. Such a listing names the version in doubt too, as no other does: a replay's doubt is of LS or later. That no table records an
// interval active proves nothing: its primary serves before one does (#590).
func neverServed(e *PGEntry, replies []peerReply, g []replyChunk, v uint64, ls uint32, plant replicaPlants) bool {
	if plant.keptInDoubtForGood {
		return false
	}
	return neverActivated(e, replies, v, ls, plant) || plant.unrecordedIsNever && e.Activated < ls && !e.decisionGivenUp() || slices.ContainsFunc(g, func(c replyChunk) bool {
		r := &replies[c.reply]
		return r.decided == ls && vouches(r, plant) && c.Listed && c.Kept == v && c.Doubt == v
	})
}

// neverActivated reports whether the replies prove that no interval after v's own, up to ls, activated: each has a disk that vouches, was up in
// it and persisted no decision as new. An interval activates only once each such disk persisted its decision (tryActivate), and a disk answers
// only while its store persists none (PeerPage), so it never will. An interval an operator gave up may have activated past ls with no disk left to say so.
func neverActivated(e *PGEntry, replies []peerReply, v uint64, ls uint32, plant replicaPlants) bool {
	if e.decisionGivenUp() && !plant.givenUpSaysNever {
		return false
	}
	idle := func(j uint32) bool {
		return !plant.idleUnheard && slices.ContainsFunc(replies, func(r peerReply) bool {
			return vouches(&r, plant) && r.decided < j && (upIn(e, r.disk, j) || plant.anyProvesIdle)
		})
	}
	for j := intervalOf(v) + 1; j <= ls; j++ {
		if !idle(j) && !(plant.oneProvesIdle && idle(ls)) {
			return false
		}
	}
	return true
}

// disproved reports whether peering drops v, the version LS fixed, and the version it keeps instead. LS kept v as a member it
// did not reach might hold it acknowledged. A disk that vouches and persisted the decision of v's own interval was up in it and
// had to log v before any client heard OK: holding none of it, it proves that none did. So does one that persisted a later
// decision, which kept less than v on such a proof. As v was never served either (neverServed), no client can miss it. That
// disk holds every write acknowledged before v, so its newest whole version is kept: unless it names one in doubt above that, which may
// have been acknowledged and rotted there, so such a disk has no say. While an up member can serve v it stays.
func disproved(e *PGEntry, replies []peerReply, g []replyChunk, v uint64, ls uint32, plant replicaPlants) (kept uint64, ok bool) {
	if !neverServed(e, replies, g, v, ls, plant) && !plant.dropsServed ||
		hasSource(e, replies, g, func(c *replyChunk) bool { return leftOffAbove(&c.ChunkPeer, v) && vouches(&replies[c.reply], plant) }) {
		return 0, false
	}
	for i := range replies {
		r := &replies[i]
		if !vouches(r, plant) || r.decided < intervalOf(v) && !plant.dropsUnproved {
			continue
		}
		j := slices.IndexFunc(g, func(c replyChunk) bool { return c.reply == i })
		if j < 0 {
			ok = true
		} else if c := &g[j]; c.Whole < v && (!c.Listed && (c.Doubt <= c.Whole || plant.doubterProves && c.Doubt < v) || plant.dropsUnproved) {
			kept, ok = max(kept, c.Whole), true
		}
	}
	return kept, ok
}

// leftOffAbove reports whether a member lists nothing and holds v or a later version, which rests on it, whole.
func leftOffAbove(c *ChunkPeer, v uint64) bool { return !c.Listed && c.Whole >= v }

// refusedUnread refuses read rd at primary l where its decision left the chunk unfound, or did and said that its version was never
// served, though a copy landed since: for as long as that decision is the newest, a member that lists the version, or lists it again
// as it lost the record that ended its copy, tells peering that nobody read it. The client asks again: the first copy to land has
// the primary ask for the next interval (endRecovery), whose decision finds the version whole.
func (r *Replica) refusedUnread(ctx *core.Context, peer core.NodeID, rd *Read, l *lead, out *ReplicaOutput) bool {
	k, _ := l.decision(rd.Chunk)
	rp := Response{Kind: KindReadReply, Status: StatusUnfound}
	if !k.unfound {
		if !k.unserved || r.plant.servesUnproved || r.plant.servesRecopied && !k.lacking {
			return false
		}
		rp = r.refusal(rd.PG.PG)
		rp.Kind = KindReadReply
	}
	r.answer(ctx, peer, rd.ID, &rp, core.NoBuf, out)
	return true
}
