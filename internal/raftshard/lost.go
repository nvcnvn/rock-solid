package raftshard

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// Lose takes a record replay passed as lost at lsn, whose header holds a Raft blob of owner,
// before the Replayed events past it, a shard's in any order: the earliest counts. A shard on the round driver that needs it halts for good
// under its ID: it is mailed none of its blobs from lsn on, so its storage holds a whole prefix of
// its log, its MailRecovered names lsn, and every checkpoint names it with a replay LSN before
// lsn, so each restart finds the record lost again and halts it again, until the control plane
// removes it; its owner goes to no new shard while the record can replay. Lose reports false for
// a hosted shard that needs the record, which cannot halt.
func (h *Host) Lose(owner uint32, lsn uint64) bool {
	if k, ok := h.at[owner]; ok {
		return lsn <= h.shards[k].from
	}
	if r, ok := h.remoteAt[owner]; ok {
		if rs := &h.remote[r]; lsn > rs.from {
			if rs.lost == 0 || lsn < rs.lost {
				rs.lost = lsn
			}
			h.retire(owner, lsn)
		}
	}
	return true
}

// Unhalted reports a shard that no record passed as lost halts (Lose): a round of it recovery forgot, no one would tell it of.
func (h *Host) Unhalted() bool {
	return len(h.shards) > 0 || slices.ContainsFunc(h.remote, func(rs remoteShard) bool { return rs.lost == 0 })
}

// skip takes a replayed blob of a shard on the round driver that it is not mailed: it is dead,
// and past a record of the shard replay passed as lost, its owner goes to no new shard while it
// can replay, as the shard never learns of it.
func (h *Host) skip(rs *remoteShard, ref disklog.BlobRef) {
	h.dead = append(h.dead, ref)
	if rs.lost != 0 && ref.LSN > rs.lost {
		h.retire(rs.owner, ref.LSN)
	}
}

// replayLSN is the replay LSN a checkpoint whose base is the durable LSN durable names the shard
// with: the one it reported, at most durable, and before a record of it replay passed as lost.
func (rs *remoteShard) replayLSN(durable uint64) uint64 {
	if rs.lost != 0 {
		return min(rs.replay, durable, rs.lost-1)
	}
	return min(rs.replay, durable)
}
