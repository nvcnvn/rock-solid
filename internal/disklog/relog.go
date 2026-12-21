package disklog

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// Relog queues on the hot stream an entry its owner logged before, unchanged, so that replay
// finds it again past a replay floor that passed its first record: on the shared lane a write with
// its blocks in its buffer and their checksums as the first record holds them, or an entry with no
// blocks; on the slot lane, beside the other slot headers, a slot write's entry alone with its
// slot's checksums, the slot in use. It goes ahead of the ordinary items queued on either hot
// lane, so a backlog cannot fill the disk while the replay floor waits for it, and items its owner
// submits after it get no earlier LSN.
func (l *Log) Relog(ctx *core.Context, it Item, out *Output) (Ticket, error) {
	if l.err != nil {
		return 0, l.err
	}
	e := &it.Entry
	switch {
	case isCheckpointKind(e) || e.Kind == EntryCopy:
		return 0, ErrReservedKind
	case e.Kind == EntrySlot:
		if it.Buf != core.NoBuf || len(it.CRCs) != core.BlocksPerChunk || e.Segment >= l.sb.SegmentCount || e.Slot >= l.slots.per || l.usage[e.Segment].State != SegmentSlot || l.usage[e.Segment].Live&(1<<e.Slot) == 0 {
			return 0, ErrMalformed
		}
	case it.CRCs != nil && len(it.CRCs) != int(e.Count):
		return 0, ErrMalformed
	default:
		if err := l.accept(ctx, &it); err != nil {
			return 0, err
		}
	}
	lane := laneHot
	if e.Kind == EntrySlot {
		lane = laneSlot
	}
	t := l.nextTicket
	l.nextTicket++
	l.lanes[lane].q.pushRelog(queued{ticket: t, entry: it.Entry, buf: it.Buf, crcs: it.CRCs, relog: true})
	l.startRounds(ctx, out)
	return t, nil
}

// pushRelog puts relog it behind the relogs at the head of q, ahead of its other items.
func (q *queue) pushRelog(it queued) {
	k := 0
	for k < q.len() && q.at(k).relog {
		k++
	}
	q.items = slices.Insert(q.items, q.head+k, it)
}

// order is item q's place in the hot stream's submit order: a relog comes ahead of every other
// item, relogs among themselves by ticket.
func (q *queued) order() Ticket {
	if q.relog {
		return q.ticket
	}
	return q.ticket | 1<<63
}

// lowest is the lowest ticket in q, a non-empty queue: relogs at its head have tickets above the
// items queued before them.
func (q *queue) lowest() Ticket {
	t := q.at(0).ticket
	for k := 0; k < q.len(); k++ {
		t = min(t, q.at(k).ticket)
		if !q.at(k).relog {
			break
		}
	}
	return t
}
