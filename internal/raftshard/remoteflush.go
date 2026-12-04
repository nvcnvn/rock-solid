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

// unflush ends rs's flush, unless it ended, with the running checkpoint's manifest naming rs with
// the runs its begin named: rs writes no more of it, and a restart that restores rs from that
// manifest would load a tree lacking what the pieces it did not write would have held.
func (rs *remoteShard) unflush(log *disklog.Log) {
	f := rs.flush
	if f.done {
		return
	}
	if err := log.CheckpointUnflushed(rs.owner, rs.runs, rs.bounds); err != nil {
		panic(fmt.Sprintf("raftshard: shard %d's flush cut, its runs %v, bounds %v: %v", rs.owner, rs.runs, rs.bounds, err))
	}
	f.done, f.named, f.roots = true, false, nil
}
