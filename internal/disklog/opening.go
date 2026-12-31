package disklog

import (
	"cmp"
	"math"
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
// nobody before Opened. An item submitted earlier begins the log too, and waits for the round behind the empty record.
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
	if !ok && l.look.left != nil {
		l.look.want = true
		return false
	}
	if !ok {
		l.noteOpened(out)
		return true
	}
	l.unopened = true
	l.startRound(ctx, t, out)
	return false
}

// noteOpened notes that no empty record is owed or under way, and reports the first time that the log is open.
func (l *Log) noteOpened(out *Output) {
	if l.unopened = false; !l.opened {
		l.opened = true
		out.Events = append(out.Events, Event{Kind: Opened, LSN: l.durableLSN})
	}
}

// owes reports whether an empty record goes next: a start's first, or one more to name the manifest where the first had no segment to open. It goes as
// soon as a segment is free, or a round is all that a freed slot waits for, as no write the log may get need open a segment: with whole chunks
// kept from the slots they may find no room before.
func (l *Log) owes() bool {
	if l.unopened || !l.unnamed {
		return l.unopened
	}
	_, free := l.firstFree() // The log is open: each second look that ends asks again.
	return free || len(l.slots.held) > 0
}

// openTarget is where the empty record goes: a segment of its own, from the reserve too, where no header the start keeps names the manifest it loaded.
func (l *Log) openTarget() (target, bool) {
	roll := func(ok bool, seg uint32) (target, bool) {
		return target{lane: laneHot, segment: seg, seq: l.nextSeq, offset: 1, roll: true}, ok
	}
	if l.unnamed {
		if seg, ok := l.firstFree(); ok {
			return roll(ok, seg)
		}
	}
	for _, i := range [...]int{laneHot, laneCold, laneMeta} {
		if c := l.lanes[i].asm; c.segment != 0 && c.next < l.sb.SegmentBlocks {
			return target{lane: i, segment: c.segment, seq: c.seq, offset: c.next}, true
		}
	}
	seg, ok := l.nextFree()
	return roll(ok && l.freeCount() > l.reserve, seg)
}

// unnamed reports that no segment this start keeps in use has a header that names the manifest it loaded: the last one that does lies in a segment
// that may be used for anything next. Written over, it would have the next start load an older manifest, whose replay misses the segments used again
// since. So until a round names the manifest anew no slot is taken, and no slot segment is erased as it is freed.
func (r *Recovery) unnamed() bool {
	return r.hasManifest && !slices.ContainsFunc(r.segs, func(s segInfo) bool { return s.state == segUsed && s.names == r.manifestPos.LSN })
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
	return st.laterFirst[st.i] <= d.Record.LSN && slices.ContainsFunc(st.segs[st.i+1:], func(seg uint32) bool {
		info := &r.segs[seg]
		return info.hasFirst() && info.first.lsn <= d.Record.LSN && info.first.knows > d.knows()
	})
}

// laterFirsts is, for each of a lane's segments, the lowest LSN a later one begins at. LSNs rise along a lane, so outrun looks no further for a record but
// one from before a start.
func (r *Recovery) laterFirsts(segs []uint32) []uint64 {
	low, lowest := make([]uint64, len(segs)), uint64(math.MaxUint64)
	for i, seg := range slices.Backward(segs) {
		low[i] = lowest
		if info := &r.segs[seg]; info.hasFirst() {
			lowest = min(lowest, info.first.lsn)
		}
	}
	return low
}

// loseOutranked takes a whole record from before a start for lost, which may have been acknowledged as that start did not see it, and reports whether it
// did. One with no entries held nothing, one at or before the replay point an index covers, and one with a rebuilt first sector was dropped already.
// It stays where it lies, and its segment as it is until a checkpoint passes it (appendable, Log), so that each start until then finds it.
func (r *Recovery) loseOutranked(d *DecodedRecord, seg uint32) bool {
	if len(d.Entries) == 0 || d.rebuilt || d.Record.LSN <= r.minReplay {
		return false
	}
	r.outranked = append(r.outranked, LostRecord{LSN: d.Record.LSN, Entries: slices.Clone(d.Entries)})
	r.outrankedIn = append(r.outrankedIn, seg)
	return true
}

// Outranked is the records replay passed as lost so far that read whole, from before a start that did not see them, in no order: the log gave the LSN of
// each to another record, so LostRecords does not name them.
func (r *Recovery) Outranked() []LostRecord { return r.outranked }

// firstLost is the first LSN of LostRecords, or else of Outranked, 0 for none.
func (r *Recovery) firstLost() (lsn uint64) {
	if len(r.lost) > 0 {
		return r.Lost()
	}
	for _, l := range r.outranked {
		lsn = min(cmp.Or(lsn, l.LSN), l.LSN)
	}
	return lsn
}

// over reports which of two records of one LSN is the log's: not one whose first sector was rebuilt, which a start dropped and did not see,
// nor one that knows less to be durable, from before a start.
func (d *DecodedRecord) over(o *DecodedRecord) bool {
	if d.rebuilt != o.rebuilt {
		return o.rebuilt
	}
	return d.knows() > o.knows()
}

// behindOutranked reports a place behind a record from before a start in its segment. What lies there is from before that start too, whatever it knows,
// as no lane goes on in such a segment: taken for the log's, it would go over what was written since, or tie with it.
func (r *Recovery) behindOutranked(seg, block uint32) bool {
	at := r.segs[seg].outranked
	return at != 0 && at < block && !r.trustsBehind
}

// learn takes in what record d, the next of the log, says of the records before it.
func (r *Recovery) learn(d *DecodedRecord) {
	r.known = d.knows()
	if len(d.Entries) > 0 {
		r.filled = d.Record.LSN
	}
}
