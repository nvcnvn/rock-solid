package disklog

import "github.com/nvcnvn/rock-solid/internal/core"

// Relog queues on the hot stream an entry its owner logged before, unchanged, so that replay
// finds it again past a replay floor that passed its first record: on the shared lane a write with
// its blocks in its buffer and their checksums as the first record holds them, or an entry with no
// blocks; on the slot lane, beside the other slot headers, a slot write's entry alone with its
// slot's checksums, the slot in use. Items its owner submits to either hot lane after it get no
// earlier LSN.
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
	t := l.enqueue(&l.lanes[lane].q, queued{entry: it.Entry, buf: it.Buf, crcs: it.CRCs})
	l.startRounds(ctx, out)
	return t, nil
}
