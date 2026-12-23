package raftshard

import (
	"errors"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// BeginFlush asks each shard on the round driver for its part of the due checkpoint at base, a
// durable LSN: the shard marks its tree with its storage's base and flushes it, one piece at a time
// (RemotePiece, WritePieces), and the checkpoint ends only once none is Flushing. Its number is base,
// or the next after the last one given: a checkpoint begun right after one that failed may have the
// same base, and a shard's late reply to the failed one must stay stale.
func (h *Host) BeginFlush(base uint64) {
	h.lastCP = max(base, h.lastCP+1)
	h.cp = h.lastCP
	if h.plantBaseNumbers {
		h.cp = base
	}
	for i := range h.remote {
		rs := &h.remote[i]
		rs.flush = &remoteFlush{}
		h.mail = append(h.mail, Mail{Kind: MailFlush, Loop: rs.loop, Shard: rs.id, Owner: rs.owner, Base: h.cp})
	}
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
		if !slices.ContainsFunc(h.pieces, func(p remotePiece) bool { return !p.failed }) {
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

// FlushFailed ends the shards on the round driver's part of a due checkpoint that failed and
// appends to dead the pieces no run holds. A shard that wrote all it had keeps the runs it wrote,
// as its tree does, and the next checkpoint names them; another's pieces are dead.
func (h *Host) FlushFailed(dead []disklog.BlobRef) []disklog.BlobRef {
	h.cp = 0
	for i := range h.pieces {
		h.pieces[i].failed = true
	}
	for i := range h.remote {
		rs := &h.remote[i]
		f := rs.flush
		if f == nil {
			continue
		}
		if f.done {
			rs.keep(f)
		} else {
			dead = append(dead, f.pieces...)
		}
		rs.flush = nil
		h.mail = append(h.mail, Mail{Kind: MailFlushFailed, Loop: rs.loop, Shard: rs.id})
	}
	return dead
}
