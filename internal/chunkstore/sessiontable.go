package chunkstore

import "slices"

// SessionTable is the control plane's session table as a storage node checks writes against it:
// its version, the version every storage node acknowledged, the next session ID it hands out, its
// live sessions in order, each one's node, which inode owners ask to re-register, and its newest
// incarnation, 0 or absent for one whose older incarnations the table does not fence.
type SessionTable struct {
	Version, Acked, Next uint64
	Live                 []uint64
	Nodes                []uint32
	Incs                 []uint64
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
