package chunkstore

import (
	"cmp"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// SessionTable is the control plane's session table as a storage node checks writes against it:
// its version, the version every storage node acknowledged, the next session ID it hands out, its
// live sessions in order, each one's node, which inode owners ask to re-register, and its newest
// incarnation, 0 or absent for one whose older incarnations the table does not fence; and the
// volumes being deleted, in pool and volume order.
type SessionTable struct {
	Version, Acked, Next uint64
	Live                 []uint64
	Nodes                []uint32
	Incs                 []uint64
	Deleting             []DeletingVolume
}

// DeletingVolume is a volume the session table lists as being deleted: its pool and ID, the
// version first listing it, the version its current round of sweeps started at, the session ID the
// table would hand out next when it was listed, whether every store not marked down acknowledged
// its round, and whether every disk of the pool swept it.
type DeletingVolume struct {
	Pool         core.PoolID
	Volume       core.VolumeID
	Since, Round uint64
	Next         uint64
	Acked, Swept bool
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

// newer reports whether t is newer than u: a later version, or the same with later starts.
func (t *SessionTable) newer(u *SessionTable) bool {
	return t.Version > u.Version || t.Version == u.Version && t.Next > u.Next
}
