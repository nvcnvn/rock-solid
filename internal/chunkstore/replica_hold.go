package chunkstore

import "github.com/nvcnvn/rock-solid/internal/core"

// listers reports whether a member up in the lead's interval lacks something of chunk c, so a client
// write to it waits for recovery, as Ceph's wait_for_degraded_object does: own when the lead's copy,
// on disk, does, which recovery left to do or found no source of and called unfound; other when
// another up member does. With countOnly, the rule before #116, other is instead whether fewer than
// minLive members can serve it, up and lacking nothing of it or in maintenance.
func (l *lead) listers(e *PGEntry, disk uint32, minLive int, c core.ChunkID, countOnly bool) (own, other bool) {
	j := l.pending(c)
	if j < 0 {
		return l.isUnfound(c), false
	}
	n := 0
	for s, m := range e.Members {
		lacks := s < maxMembers && l.todo[j].targets&(1<<s) != 0
		if m.Disk == disk {
			own = lacks
		} else if m.Mark == MarkUp && lacks {
			other = true
		}
		if m.Mark == MarkMaint || m.Mark == MarkUp && !lacks {
			n++
		}
	}
	if countOnly {
		other = n < minLive
	}
	return own, other
}

// listedHolds reports whether client write u waits for recovery because a member up in lead l's
// interval lists its chunk, as the plants leave that hold.
func (r *Replica) listedHolds(l *lead, e *PGEntry, minLive int, u *Update) bool {
	own, other := l.listers(e, r.cfg.Disk, minLive, u.Chunk, r.plant.writeOnLister)
	return other && !r.plant.noDegradedHold ||
		own && !(r.plant.listerOrders && (edgeBytes(u.Off, u.Len) == 0 || !l.lacks(u.Chunk) || r.plant.mergeWhileLacking))
}
