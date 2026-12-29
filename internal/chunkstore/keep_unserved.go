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
	// recordedUnheard has peering take every interval up to the newest decision for one that may have served, whatever the table records.
	recordedUnheard bool
	// doubterProves takes the word of a disk that names an older version in doubt.
	doubterProves bool
	// servesUnproved has the primary serve its own copy of it in the interval that kept it so, servesRecopied once every up member has one.
	servesUnproved, servesRecopied bool
}

// neverServed reports whether version v, which e's peering over replies keeps with no source, was never served to a client: no table
// records an interval active since v's own, and one serves nobody before a table does (tryActivate, #590), or the decision of LS that fixed v
// said so of it, on the listing of a member that persisted it. Such a listing names the version in doubt too, as no other does: a replay's doubt is of LS or later.
func neverServed(e *PGEntry, replies []peerReply, g []replyChunk, v uint64, ls uint32, plant replicaPlants) bool {
	if plant.keptInDoubtForGood {
		return false
	}
	served := e.Activated
	if plant.recordedUnheard {
		served = ls
	}
	return served <= intervalOf(v) || slices.ContainsFunc(g, func(c replyChunk) bool {
		r := &replies[c.reply]
		return r.decided == ls && vouches(r, plant) && c.Listed && c.Kept == v && c.Doubt == v
	})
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
