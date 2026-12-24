package chunkstore

import (
	"cmp"
	"math"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// SessionTable is the control plane's session table as a storage node checks writes against it:
// its version, the version every storage node acknowledged, the next session ID it hands out, its
// live sessions in order, each one's node, which inode owners ask to re-register, and its newest
// incarnation, 0 or absent for one whose older incarnations the table does not fence; the
// volumes being deleted, in pool and volume order; and the lowest shard group whose purger may
// free chunks, 0 from a control plane that does not say, as a metadata restore dropped those below.
type SessionTable struct {
	Version, Acked, Next uint64
	Live                 []uint64
	Nodes                []uint32
	Incs                 []uint64
	Deleting             []DeletingVolume
	Purgers              uint64
}

// DeletingVolume is a volume the session table lists as being deleted: its pool and ID, the
// version first listing it, the version its current round of sweeps started at, the session ID the
// table would hand out next when it was listed, whether every store not marked down acknowledged
// its round, and whether every disk swept it; and how many disks the control plane's record held
// gone when the round started, which storage nodes are not sent.
type DeletingVolume struct {
	Pool         core.PoolID
	Volume       core.VolumeID
	Since, Round uint64
	Next         uint64
	Acked, Swept bool
	Gone         uint32
}

// Deletes reports whether the table lists volume v of pool as being deleted.
func (t *SessionTable) Deletes(pool core.PoolID, v core.VolumeID) bool {
	return t.deleting(pool, v) != nil
}

func (t *SessionTable) deleting(pool core.PoolID, v core.VolumeID) *DeletingVolume {
	if i, ok := slices.BinarySearchFunc(t.Deleting, DeletingVolume{Pool: pool, Volume: v}, cmpDeleting); ok {
		return &t.Deleting[i]
	}
	return nil
}

// sweepEnded reports whether rq is a sweeper's punch of volume v of pool that the store's table does
// not list as being deleted: a metadata restore brought the volume back, and the sweeper's disk has
// yet to hear of it.
func (s *Store) sweepEnded(rq *Request, pool core.PoolID, v core.VolumeID) bool {
	return sweeps(rq.Session) && !s.fence.Deletes(pool, v) && !s.plant.sweepsUnlisted
}

// purgeEnded reports whether rq is a purger's punch for a shard group that a metadata restore dropped,
// as the store's table says or, while it holds none, may say. The restored metadata names the chunk
// again, and the purger need not know: a machine that stood still may count on the lease it had.
func (s *Store) purgeEnded(rq *Request) bool {
	return rq.Session >= purgerSessions && !sweeps(rq.Session) && (s.fence.Next == 0 || rq.Session < PurgerSession(s.fence.Purgers)) && !s.plant.purgesDropped
}

func cmpDeleting(a, b DeletingVolume) int {
	if a.Pool != b.Pool {
		return cmp.Compare(a.Pool, b.Pool)
	}
	return cmp.Compare(a.Volume, b.Volume)
}

// startsRound reports whether t lists a volume, or a round of one, that u does not.
func (t *SessionTable) startsRound(u *SessionTable) bool {
	return slices.ContainsFunc(t.Deleting, func(d DeletingVolume) bool {
		o := u.deleting(d.Pool, d.Volume)
		return o == nil || o.Round != d.Round
	})
}

// Fenced reports whether session id was handed out and is no longer live.
func (t *SessionTable) Fenced(id uint64) bool {
	_, live := slices.BinarySearch(t.Live, id)
	return id != 0 && id < t.Next && !live
}

// Older reports whether inc is older than the incarnation the table holds for live session id.
func (t *SessionTable) Older(id, inc uint64) bool {
	i, live := slices.BinarySearch(t.Live, id)
	return live && i < len(t.Incs) && inc < t.Incs[i]
}

// Newer reports whether session id started after the table: its writes wait for a newer one.
func (t *SessionTable) Newer(id uint64) bool { return id != 0 && id >= t.Next && id < purgerSessions }

// purgerSessions is the first purger session, above any the control plane hands out.
const purgerSessions = 1 << 63

// PurgerSession is the session of the purger of MetaStore shard group: its punches carry the
// shard's Raft term as their incarnation, so a primary that has seen a newer term refuses an older
// one's with ErrFenced when it orders them, as it does an older incarnation's.
func PurgerSession(group uint64) uint64 { return purgerSessions | group }

// sweeps reports whether session is a disk's sweepers'.
func sweeps(session uint64) bool { return session>>62 == 3 }

// SweeperSession is the session of the sweepers of disk: a purger session the session table never
// fences, apart from every shard group's while group IDs stay below 2^62.
func SweeperSession(disk uint32) uint64 { return purgerSessions | 1<<62 | uint64(disk) }

// newer reports whether t is newer than u: a later version, or the same with later starts.
func (t *SessionTable) newer(u *SessionTable) bool {
	return t.Version > u.Version || t.Version == u.Version && t.Next > u.Next
}

// SetSessions applies t if it is newer than the table the store holds: from then on the store
// refuses, with ErrFenced when it orders them, the writes and punches of the sessions t fenced,
// those already queued included, and its index drops their resend table. A replay may bring that
// table back, so the store drops it again when it serves after one, or at its first table.
func (s *Store) SetSessions(t SessionTable) {
	if !t.newer(&s.fence) {
		return
	}
	fences := t.Next-uint64(len(t.Live)) > s.fence.Next-uint64(len(s.fence.Live))
	if t.startsRound(&s.fence) && !s.plant.ackBeforeAnswered {
		s.seq++
	}
	acks := make([]uint64, len(t.Deleting))
	for i, d := range t.Deleting {
		acks[i] = s.seq
		if j, ok := slices.BinarySearchFunc(s.fence.Deleting, d, cmpDeleting); ok && s.fence.Deleting[j].Round == d.Round {
			acks[i] = s.acks[j]
		} else if s.plant.ackBeforeAnswered {
			acks[i] = 0
		} else if s.phase != serving {
			// Replay hands back the writes it holds after this table, numbered after it: the round waits for every op.
			acks[i] = math.MaxUint64
		}
	}
	s.fence, s.acks = t, acks
	if fences && s.phase == serving {
		s.ix.forgetSessions(&s.fence)
	}
}

// awaitingReplay is the ack points of n rounds on a store that replays its log, at a restart or a rebuild: replay
// hands back the writes it holds numbered past any ack point, so each round waits for every op of its volume.
func awaitingReplay(n int) []uint64 {
	acks := make([]uint64, n)
	for i := range acks {
		acks[i] = math.MaxUint64
	}
	return acks
}

// Sessions is the session table the store holds.
func (s *Store) Sessions() *SessionTable { return &s.fence }

// Acknowledges reports whether the table the store holds lists volume v of pool and the store
// acknowledges its round: every write and recovery copy of the volume it took before applying the
// round is answered, so a sweep that starts once every store acknowledges it finds every copy the
// store will ever map. A store that cannot answer one, its PG unable to activate, holds back that
// volume alone, and one replaying acknowledges nothing, as replay may still hand back writes it holds.
func (s *Store) Acknowledges(pool core.PoolID, v core.VolumeID) bool {
	i, ok := slices.BinarySearchFunc(s.fence.Deleting, DeletingVolume{Pool: pool, Volume: v}, cmpDeleting)
	if !ok || s.phase != serving {
		return false
	}
	if s.acks[i] != 0 && !s.answering(pool, v, s.acks[i]) {
		s.acks[i] = 0
	}
	return s.acks[i] == 0
}

// Sweeps reports whether the disk may sweep volume v of pool, and the round of the volume's sweeps
// it is in: the table the store holds lists the volume unswept with that round acknowledged, and
// the store acknowledges it too, since the table counts a store marked down without its
// acknowledgement, which may return with a write it took before still to land.
func (s *Store) Sweeps(pool core.PoolID, v core.VolumeID) (round uint64, ok bool) {
	d := s.fence.deleting(pool, v)
	if d == nil || !d.Acked || d.Swept || !s.plant.passBeforeOwnAck && !s.Acknowledges(pool, v) {
		return 0, false
	}
	return d.Round, true
}

// answering reports whether an op the store took before seq, of a chunk of volume v of pool, is
// not answered.
func (s *Store) answering(pool core.PoolID, v core.VolumeID, seq uint64) bool {
	for i := range s.chunks {
		cs := &s.chunks[i]
		if !cs.live || cs.pool != pool || cs.id.Volume != v {
			continue
		}
		for _, q := range [2][]int32{cs.pending, cs.waiting} {
			if slices.ContainsFunc(q, func(oi int32) bool { o := &s.ops[oi]; return o.seq < seq && !(o.req.Recover && s.plant.copyLanded) }) {
				return true
			}
		}
	}
	return false
}

// SeeIncarnation records incarnation inc of a client session; the store refuses the older incarnations' writes and punches with ErrFenced when it orders them.
func (s *Store) SeeIncarnation(session, inc uint64) {
	if inc > s.sessions[session] {
		s.sessions[session] = inc
	}
}
