package disklog

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// Opened reports that nothing a start did not see can come back any more: its owner may answer from here on (Log.Begin).
const Opened = LostFound + 1

// openSeqs is how many open sequence numbers a start skips for each LSN of the log, which is more than any commit_depth.
const openSeqs = 1 << 10

// Begin has the log a recovery gave its owner write its first record, an empty one, and report Opened once that is durable. A round in
// flight at the crash, which this start may not have seen, knows no LSN of a later start to be durable, as every record behind the empty one
// does: from Opened on, no start takes such a round for a record of the log. The owner calls it once it takes the log for its own, and answers
// nobody before Opened; the first item submitted begins the log too.
func (l *Log) Begin(ctx *core.Context, out *Output) {
	if !l.unopened {
		out.Events = append(out.Events, Event{Kind: Opened, LSN: l.durableLSN})
		return
	}
	l.startRounds(ctx, out)
}

// open starts the empty record, alone in flight, and reports whether other rounds may start. With no block free in an ordinary or meta lane's
// segment, and no segment free outside the reserve, the log opens without one.
func (l *Log) open(ctx *core.Context, out *Output) bool {
	if l.held || l.err != nil || l.count > 0 {
		return false
	}
	t, ok := l.openTarget()
	if !ok {
		l.unopened = false
		out.Events = append(out.Events, Event{Kind: Opened, LSN: l.durableLSN})
		return true
	}
	l.startRound(ctx, t, out)
	return false
}

func (l *Log) openTarget() (target, bool) {
	for _, i := range [...]int{laneHot, laneCold, laneMeta} {
		if c := l.lanes[i].asm; c.segment != 0 && c.next < l.sb.SegmentBlocks {
			return target{lane: i, segment: c.segment, seq: c.seq, offset: c.next}, true
		}
	}
	seg, ok := l.firstFree()
	return target{lane: laneHot, segment: seg, seq: l.nextSeq, offset: 1, roll: true}, ok && l.freeCount() > l.reserve
}

// knows is the newest LSN the record proves durable, for the records behind it: an empty one, which a start writes alone, its own.
func (h *RecordHeader) knows() uint64 {
	if len(h.Entries) == 0 {
		return h.Record.LSN
	}
	return h.Record.Durable
}

// outrun reports that a segment the lane opened later begins at d's LSN or before and knows more to be durable: d is from before a start, and what
// lies behind it in the lane is the log's.
func (r *Recovery) outrun(st *laneScan, d *DecodedRecord) bool {
	return slices.ContainsFunc(st.segs[st.i+1:], func(seg uint32) bool {
		f := &r.segs[seg].first
		return f.ok && !f.doubt && f.seq == r.segs[seg].seq && f.lsn <= d.Record.LSN && f.knows > d.Record.Durable
	})
}

// over reports which of two records of one LSN is the log's: not one whose first sector was rebuilt, which a start dropped and did not see,
// nor one that knows less to be durable, from before a start.
func (d *DecodedRecord) over(o *DecodedRecord) bool {
	if d.rebuilt != o.rebuilt {
		return o.rebuilt
	}
	return d.knows() > o.knows()
}

// learn takes in what record d, the next of the log, says of the records before it.
func (r *Recovery) learn(d *DecodedRecord) {
	r.known = d.knows()
	if len(d.Entries) > 0 {
		r.filled = d.Record.LSN
	}
}
