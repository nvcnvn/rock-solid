package chunkstore

import (
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/lsm"
)

// nextCheckpoint begins the checkpoint wanted, if none runs. After one failed it waits until a round is
// durable or, if it failed for room, a segment is free (disklog.Log.CheckpointRetry), so a pass of the loop,
// which calls the store again while a replica on it replies, begins no failing one twice. The next is due
// in the failed one's place, so nobody asks again. As it writes only the memtables that one froze, it
// takes no ask (fullDue): one made since stands for the checkpoint after it.
func (s *Store) nextCheckpoint(ctx *core.Context, out *Output) {
	if s.checkpointing || s.retryAfter && !s.log.CheckpointRetry() {
		return
	}
	if due := s.log.CheckpointDue() || s.failed || s.fullDue() || s.floorDue(); due || s.stepUnnamed() || s.raft != nil && s.raft.GoneWaiting() {
		s.beginCheckpoint(ctx, due, out)
	}
}

// beginCheckpoint starts a checkpoint: one that is due flushes the memtable, and one begun only
// for a merge step writes the step and a manifest, keeping the replay LSN.
func (s *Store) beginCheckpoint(ctx *core.Context, due bool, out *Output) {
	tree := s.ix.Tree()
	froze, err, replayLSN := false, error(nil), s.replayPoint()
	if due {
		s.failed = true
		s.ix.Pass(replayLSN)
		froze, err = tree.BeginFlush()
	} else {
		err = tree.BeginStepFlush()
	}
	if err != nil {
		panic("chunkstore: flush begun while one runs: " + err.Error())
	}
	if froze || due && !tree.Frozen() {
		s.replayLSN = replayLSN
	}
	s.idx = append(s.idx[:0], disklog.CheckpointIndex{Owner: indexOwnerID, ReplayLSN: s.replayLSN, Runs: tree.CarriedRuns(), Bounds: tree.Bounds()})
	s.idx, err = s.beginShards(ctx, due, s.log.DurableLSN(), s.idx)
	if err != nil {
		s.piecesDead(tree.FlushFailed())
		s.shardFlushesFailed()
		s.stop(ctx, err, out)
		return
	}
	begin := s.log.BeginCheckpoint
	if !due {
		begin = s.log.BeginStepCheckpoint
	}
	if err := begin(s.idx); err != nil {
		s.piecesDead(tree.FlushFailed())
		s.shardFlushesFailed()
		return
	}
	s.checkpointing, s.failed, s.pieceTree, s.piecesDone = true, false, 0, false
	s.beginRemote(due, out)
	s.nextPiece(ctx, out)
}

// nextPiece hands the log the flush's next run piece, once the one before it is durable.
func (s *Store) nextPiece(ctx *core.Context, out *Output) {
	if s.phase != serving {
		return
	}
	buf, err := ctx.Pool.AllocCleaning(int(s.log.MaxBlobBytes()))
	s.pieceWait = err != nil
	if err != nil {
		return
	}
	tree, owner := s.tree(s.pieceTree)
	length, root, err := tree.NextPiece(ctx.Pool.Bytes(buf))
	for err == nil && length == 0 && s.pieceTree < s.cpShards {
		s.pieceTree++
		tree, owner = s.tree(s.pieceTree)
		length, root, err = tree.NextPiece(ctx.Pool.Bytes(buf))
	}
	if err == nil && (s.plant.failCheck || s.plant.failChecks) {
		s.plant.failCheck, err = false, lsm.ErrCheck
	}
	if err != nil {
		ctx.Pool.Free(buf)
		s.indexBroken(ctx, err, out)
		return
	}
	if length == 0 {
		ctx.Pool.Free(buf)
		s.piecesDone = true
		s.endCheckpoint(ctx, out)
		return
	}
	if w := tree.PieceWorker(); w > 0 {
		s.piece, err = s.log.MergePiece(ctx, w, owner, buf, uint64(length), root, &s.lout)
	} else {
		s.piece, err = s.log.CheckpointPiece(ctx, owner, buf, uint64(length), root, &s.lout)
	}
	if err != nil {
		ctx.Pool.Free(buf)
		s.stop(ctx, err, out)
		return
	}
	s.inPiece = true
	s.piecesOut++
}

// endCheckpoint ends the running checkpoint once its trees on this loop and the shards on the
// round driver have handed the log all their pieces.
func (s *Store) endCheckpoint(ctx *core.Context, out *Output) {
	if !s.piecesDone || s.raft != nil && s.raft.Flushing() {
		return
	}
	s.piecesDone = false
	if err := s.log.EndCheckpoint(ctx, &s.lout); err != nil {
		s.stop(ctx, err, out)
	}
}
