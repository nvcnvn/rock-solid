package loop

import (
	"errors"
	"fmt"

	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// countDrained counts the tickets the log's stall failed in its LogMachine's output, which only
// the log keeps for the batches holding them.
func (lg *Log) countDrained() {
	if lg.log == nil {
		return
	}
	if lg.drained = lg.log.TakeDrained(lg.drained[:0]); len(lg.drained) > 0 {
		lg.count(&disklog.Event{Kind: disklog.Failed, Err: disklog.ErrNoSpace, Tickets: lg.drained})
	}
}

// count counts the outcome of ev against the records of the batches holding its tickets, and
// reports whether they held every ticket ev names.
//
// A batch's records go to the hot lanes in one run of submits, which the log takes into rounds in
// submit order, and its stall fails every item queued there, so the records it fails for room
// are a suffix of the batch, after every one that lands. A shard whose own records all landed is
// told durable; one whose round lost a record lost its last, which holds its hard state, so
// replay drops the torn round and a replica that starts again from its storage meets no round of
// its own it no longer knows (floorf1 review B1). A ticket landing after one failed for room is a
// broken invariant of the log.
func (lg *Log) count(ev *disklog.Event) bool {
	var err error
	switch ev.Kind {
	case disklog.Durable:
	case disklog.Failed, disklog.InDoubt:
		err = ev.Err
	default:
		return false
	}
	all := true
	for k, t := range ev.Tickets {
		held := false
		for j := lg.head; j < len(lg.batches); j++ {
			b := &lg.batches[j]
			if t < b.first || t >= b.end {
				continue
			}
			b.left--
			s := &b.h.slots[b.seq%uint64(len(b.h.slots))]
			i := s.at[t-b.first]
			switch {
			case err == nil:
				s.refs[i] = disklog.BlobRef{Segment: ev.Segment, Block: ev.Block, LSN: ev.LSN, Entry: uint16(k)}
				b.landed = max(b.landed, t+1)
			case errors.Is(err, disklog.ErrNoSpace):
				b.short = min(b.short, t)
				fallthrough
			default:
				s.errs[i] = err
			}
			if b.landed > b.short {
				panic(fmt.Sprintf("loop: disk %d's log landed ticket %d of a batch after failing ticket %d for room", lg.disk, b.landed-1, b.short))
			}
			held = true
			break
		}
		all = all && (held || t == disklog.NoTicket)
	}
	return all
}

// outcome is what the shard k of s, whose records start at from, is told: the first error of its
// records, or else their places, and which of them are Raft blobs; one failed with
// ErrBatchOverPool or ErrBatchStarved holds no records.
func (s *slot) outcome(k, from int) (refs []disklog.BlobRef, raft []bool, err error) {
	end := s.ends[k]
	refs, raft = s.refs[from:end], s.raft[from:end]
	for _, e := range s.errs[from:end] {
		if e != nil {
			err = e
			break
		}
	}
	switch {
	case k >= len(s.shards)-s.over:
		err = ErrBatchOverPool
	case s.starved:
		err = ErrBatchStarved
	}
	if err != nil {
		refs = nil
	}
	return refs, raft, err
}
