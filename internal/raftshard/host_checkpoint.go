package raftshard

import (
	"errors"
	"slices"

	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// BeginFlush asks each shard on the round driver for its part of the due checkpoint at base, a
// durable LSN: the shard marks its tree with its storage's base and flushes it, one piece at a time
// (RemotePiece, WritePieces), and the checkpoint ends only once none is Flushing. Its number is base,
// or the next after the last one given: a checkpoint begun right after one that failed may have the
// same base, and a shard's late reply to the failed one must stay stale.
func (h *Host) BeginFlush(base uint64) { h.beginFlush(base, MailFlush) }

// BeginStepFlush asks each shard on the round driver that waits for its merge step to be named
// (RemoteStep) for its part of the step checkpoint the log has begun, as BeginFlush does.
func (h *Host) BeginStepFlush() {
	if h.StepWaiting() {
		h.beginFlush(0, MailStepFlush)
	}
}

func (h *Host) beginFlush(base uint64, kind MailKind) {
	h.lastCP = max(base, h.lastCP+1)
	h.cp = h.lastCP
	if h.plantBaseNumbers {
		h.cp = base
	}
	for i := range h.remote {
		rs := &h.remote[i]
		if kind == MailStepFlush && !rs.step {
			continue
		}
		rs.step, rs.flush = false, &remoteFlush{}
		h.mail = append(h.mail, Mail{Kind: kind, Loop: rs.loop, Shard: rs.id, Owner: rs.owner, Base: h.cp})
	}
}

// RemoteStep takes the ask of owner's shard on the round driver for a checkpoint to name a merge
// step its tree installed (loop.ReplyStep).
func (h *Host) RemoteStep(owner uint32) {
	if r, ok := h.remoteAt[owner]; ok {
		h.remote[r].step = true
	}
}

// StepWaiting reports whether a shard on the round driver asked for a checkpoint to name a merge
// step since the last one begun.
func (h *Host) StepWaiting() bool {
	return slices.ContainsFunc(h.remote, func(rs remoteShard) bool { return rs.step })
}

// WritePieces hands the log, as pieces of the running checkpoint, those the shards on the round
// driver replied; one the pool has no buffer for waits for a later call. One at a
// time may take the cleaning reserve. Once durable, Durable mails its place to its
// shard, which replies its next.
func (h *Host) WritePieces(ctx *core.Context, out *disklog.Output) error {
	for i := range h.remote {
		rs := &h.remote[i]
		f := rs.flush
		if f == nil || f.next == nil {
			continue
		}
		alloc := ctx.Pool.Alloc
		if len(h.pieces) == 0 {
			alloc = ctx.Pool.AllocCleaning
		}
		buf, err := alloc(len(f.next))
		if errors.Is(err, core.ErrPoolExhausted) {
			return nil
		}
		if err != nil {
			return err
		}
		copy(ctx.Pool.Bytes(buf), f.next)
		t, err := h.Log.CheckpointPiece(ctx, rs.owner, buf, uint64(len(f.next)), f.root, out)
		if err != nil {
			ctx.Pool.Free(buf)
			return err
		}
		h.pieces = append(h.pieces, remotePiece{ticket: t, owner: rs.owner, root: f.root})
		f.next = nil
	}
	return nil
}

// pieceDurable takes the place of a piece in flight, if ticket t is one, and reports whether it was.
func (h *Host) pieceDurable(t disklog.Ticket, ref disklog.BlobRef) bool {
	k := slices.IndexFunc(h.pieces, func(p remotePiece) bool { return p.ticket == t })
	if k < 0 {
		return false
	}
	p := h.pieces[k]
	h.pieces = slices.Delete(h.pieces, k, k+1)
	r, ok := h.remoteAt[p.owner]
	if !ok || h.remote[r].flush == nil {
		h.gone = append(h.gone, ref)
		return true
	}
	rs := &h.remote[r]
	rs.flush.pieces = append(rs.flush.pieces, ref)
	if p.root {
		rs.flush.roots = append(rs.flush.roots, ref)
	}
	h.mail = append(h.mail, Mail{Kind: MailPiece, Loop: rs.loop, Shard: rs.id, Owner: rs.owner, Ref: ref, Base: h.cp})
	return true
}

// Checkpointed mails each shard on the round driver that flushed under the running checkpoint
// that its manifest is durable, naming the runs it wrote, base the base of the due manifest before
// it, or 0 after a step one: the shard compacts to what its mark recorded, and writes again what it keeps at or before
// base, as Rewrite does for a hosted shard when the next checkpoint begins; its tree then
// reports the pieces the manifest left out (RemoteDead). The first manifest naming a replica, or
// one a shard asked for (RemoteName), asks the log to name it in a segment header
// (disklog.Log.NameNewest), as only one a header names is the one a restart loads, so a round the
// shard starts after the mail is durable only once a restart loads that manifest or a later one;
// so does the first manifest leaving out a removed one, so a restart
// soon restores it no more, and Retry writes a round to open that segment (name).
func (h *Host) Checkpointed(base uint64) {
	h.cp = 0
	if h.leaving {
		h.leaving, h.naming = false, true
		h.Log.NameNewest()
	}
	for i := range h.remote {
		rs := &h.remote[i]
		if rs.flush == nil {
			continue
		}
		if !rs.named && rs.rep != (disklog.Replica{}) || rs.flush.name {
			rs.named = true
			h.Log.NameNewest()
		}
		rs.keep(rs.flush)
		h.mail = append(h.mail, Mail{Kind: MailCheckpointed, Loop: rs.loop, Shard: rs.id, Base: base})
	}
}

// FlushFailed ends the shards on the round driver's part of a checkpoint that failed. Which of
// the pieces a shard wrote are dead only its tree knows, as it keeps the runs and merge steps it
// wrote whole for the next checkpoint to name: every piece it was mailed stays live until the shard
// replies it dead (RemoteDead). The log itself drops one it was not, as that lands after the failure.
func (h *Host) FlushFailed() {
	h.cp, h.pieces = 0, h.pieces[:0]
	for i := range h.remote {
		rs := &h.remote[i]
		f := rs.flush
		if f == nil {
			continue
		}
		if h.plantGuessDead && !f.done {
			h.gone, f.pieces = append(h.gone, f.pieces...), nil
		}
		rs.unnamed, rs.flush = append(rs.unnamed, f.pieces...), nil
		h.mail = append(h.mail, Mail{Kind: MailFlushFailed, Loop: rs.loop, Shard: rs.id})
	}
}

// rewrite decides what of hd, with no round of its own in flight or waiting and no full rewrite
// going out, a checkpoint whose last manifest's base is lsn writes again: a round of its hard
// state or, with none yet, of its base, returned, or a full rewrite, which it starts in hd.rw.
func (hd *hosted) rewrite(lsn uint64) (Round, bool) {
	if len(hd.refs) == 0 || hd.refs[0].LSN > lsn {
		return Round{}, false
	}
	if hd.newest < 0 {
		return Round{Snapshot: raftpb.Snapshot{Metadata: hd.st.Base()}}, hd.onlyBoot()
	}
	newest := &hd.rounds[hd.newest]
	switch {
	case hd.rounds[0].last > newest.state.Commit:
		if hd.st.took == hd.done {
			hd.rw = newRewriting(hd.st, newest)
		}
	case hd.newest == 0 && hd.rounds[0].last <= hd.compacted:
		return Round{HardState: newest.state, Removed: newest.removed, Deleted: newest.deleted}, true
	}
	return Round{}, false
}
