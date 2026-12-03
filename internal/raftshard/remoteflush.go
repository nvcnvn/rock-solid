package raftshard

import (
	"fmt"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// remoteFlush is a shard on the round driver's part of a due checkpoint: the piece it replied
// that waits for the log, if any, root if that is a run's last, the pieces written and the roots
// among them, done once it has written all it has, and named once it has named the runs its
// flush carries, with their bounds.
type remoteFlush struct {
	next    []byte
	root    bool
	pieces  []disklog.BlobRef
	roots   []disklog.BlobRef
	done    bool
	named   bool
	carried []disklog.BlobRef
	bounds  []disklog.MergeBound
	// name says the shard asked that this manifest be named in a segment header (RemoteName).
	name bool
}

// keep makes what f wrote, and the runs it named as carried, rs's runs, as a manifest naming them
// does, and ends f.
func (rs *remoteShard) keep(f *remoteFlush) {
	if f.named {
		rs.runs, rs.bounds = f.carried, f.bounds
	}
	rs.runs, rs.pieces, rs.flush = append(slices.Clip(rs.runs), f.roots...), append(rs.pieces, f.pieces...), nil
}

// unflush has the running checkpoint's manifest name rs with the runs its begin named, unless
// rs's flush ended: rs is off its loop, and a restart before a manifest leaving it out is named
// restores it from them, as what its flush carried lacks the pieces it has yet to write.
func (rs *remoteShard) unflush(log *disklog.Log) {
	if rs.flush.done {
		return
	}
	if err := log.CheckpointUnflushed(rs.owner, rs.runs, rs.bounds); err != nil {
		panic(fmt.Sprintf("raftshard: shard %d removed mid-flush, its runs %v, bounds %v: %v", rs.owner, rs.runs, rs.bounds, err))
	}
}
