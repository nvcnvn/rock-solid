package chunkstore

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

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

// resent answers a client write sent again from the resend table, after the holds every write
// waits on, rather than ordering it again: one at or below its session's watermark Stale, since its
// client heard an earlier attempt's answer; one a version this primary has pending took, with that
// version's outcome; and one a version its disk has mapped took, OK with that version.
func (r *Replica) resent(ctx *core.Context, ev *core.Event, u *Update, pgs uint32, out *ReplicaOutput) bool {
	if r.plant.noResendTable {
		return false
	}
	ver, stale := r.st.Index().Resent(u.PG.PG.Pool, u.Chunk, pgs, u.Session, u.Incarnation, uint64(u.ID))
	j := slices.IndexFunc(r.vers, func(v version) bool {
		return !v.recover && !v.done && v.msgID == u.ID && v.u.PG.PG.Pool == u.PG.PG.Pool && v.u.Chunk == u.Chunk && v.u.Session == u.Session && v.u.Incarnation == u.Incarnation
	})
	switch {
	case stale:
		out.note(trace.OutStale, uint64(u.ID), u.Chunk.Hash(), u.Session<<32|u.Incarnation, 0, 0)
		r.reply(ctx, ev.Peer, u.ID, Response{Status: StatusStale}, out)
	case j >= 0 && r.plant.resendAtOnce && r.vers[j].ordered:
		out.note(trace.OutReanswer, u.Chunk.Hash(), r.vers[j].u.Version, uint64(u.ID), 0, 0)
		r.reply(ctx, ev.Peer, u.ID, Response{Version: r.vers[j].u.Version}, out)
	case j >= 0:
		r.dups = append(r.dups, dup{orig: r.vers[j].req, peer: ev.Peer, msgID: u.ID, chunk: u.Chunk})
	case ver != 0:
		out.note(trace.OutReanswer, u.Chunk.Hash(), ver, uint64(u.ID), 0, 0)
		r.reply(ctx, ev.Peer, u.ID, Response{Version: ver}, out)
	default:
		return false
	}
	freeBuf(ctx, ev.Msg.Buf)
	return true
}
