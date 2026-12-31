package disklog

import (
	"encoding/binary"
	"fmt"
	"math/bits"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// FormatTrims is how many of format's trims are in flight at once.
const FormatTrims = formatTrims

// FirstTrimmed is the first segment format trims.
func FirstTrimmed(g Geometry) uint32 { return g.firstTrimmed() }

// BreakEncoding makes every round corrupt its header image with f before it is checked
// and written, as a deliberately broken encoder would.
func BreakEncoding(l *Log, f func(head []byte)) {
	l.breakRound = func(head []byte, _ *round) { f(head) }
}

// MisreportPayloads makes every round report its last entry's payload a byte late.
func MisreportPayloads(l *Log) {
	l.breakRound = func(_ []byte, r *round) { r.payloads[len(r.payloads)-1]++ }
}

// PadWrites makes every round write one block more than its record.
func PadWrites(l *Log) {
	l.breakRound = func(_ []byte, r *round) { r.vec = append(r.vec, core.IOVec{Buf: r.head, Len: core.BlockSize}) }
}

// SwapTickets makes every round of two or more items report its first two items' tickets swapped.
func SwapTickets(l *Log) {
	l.breakRound = func(_ []byte, r *round) {
		if len(r.tickets) >= 2 {
			r.tickets[0], r.tickets[1] = r.tickets[1], r.tickets[0]
		}
	}
}

// LoseNewest plants the bug of dropping the newest item queued on stream without an event: its
// ticket was handed out and its buffer is freed. It reports whether an item was queued.
func LoseNewest(l *Log, ctx *core.Context, stream Stream) bool {
	q := &l.lanes[laneOf(stream, 0)].q
	if q.len() == 0 {
		return false
	}
	if it := q.at(q.len() - 1); it.buf != core.NoBuf {
		ctx.Pool.Free(it.buf)
	}
	q.items = q.items[:len(q.items)-1]
	return true
}

// LoseOldestRound plants the bug of dropping the oldest round in flight without an event. It
// reports whether a round was in flight.
func LoseOldestRound(l *Log) bool {
	if l.count == 0 {
		return false
	}
	l.first = (l.first + 1) % len(l.rounds)
	l.count--
	return true
}

// QueuedTickets is the tickets of the items waiting for a round, as events would report them.
func QueuedTickets(l *Log) []Ticket {
	var ts []Ticket
	for i := range l.lanes {
		q := &l.lanes[i].q
		for j := range q.len() {
			ts = append(ts, visible(q.at(j).ticket, &q.at(j).entry))
		}
	}
	return ts
}

// InFlightTickets is the tickets of the rounds in flight that a disk error has not abandoned.
func InFlightTickets(l *Log) []Ticket {
	var ts []Ticket
	for i := range l.count {
		if r := l.round(i); !r.abandoned {
			for j, t := range r.tickets {
				ts = append(ts, visible(t, &r.entries[j]))
			}
		}
	}
	return ts
}

// RoundTickets is the tickets of the round in flight at lsn, as its Durable event would report them.
func RoundTickets(l *Log, lsn uint64) []Ticket {
	for i := range l.count {
		if r := l.round(i); r.lsn == lsn {
			ts := make([]Ticket, len(r.tickets))
			for j, t := range r.tickets {
				ts[j] = visible(t, &r.entries[j])
			}
			return ts
		}
	}
	return nil
}

// AppendAnywhere lets rounds append to a segment whose opening round is still in flight, as
// a log without that rule would.
func AppendAnywhere(l *Log) { l.appendAnywhere = true }

// FixRecordCRC recomputes the header checksum of the record header at the start of b.
func FixRecordCRC(b []byte) {
	n := int(binary.LittleEndian.Uint16(b[recHeaderBlocks:])) * core.BlockSize
	fixCRC(b[:n], recCRC)
}

// FixSegmentCRC recomputes the checksum of the segment header at the start of b.
func FixSegmentCRC(b []byte) { fixCRC(b[:core.BlockSize], sgCRC) }

// FreeSegments is the number of segments the log may open.
func FreeSegments(l *Log) int {
	n := 0
	for _, w := range l.free {
		n += bits.OnesCount64(w)
	}
	return n
}

// SegmentUsageOf is the log's segment usage table as of its durable LSN.
func SegmentUsageOf(l *Log) []SegmentUsage { return l.usageRows(0) }

// CheckMetaLive reports a metadata segment whose live blocks are not those its live pieces touch,
// which holds at every step while every blob of the metadata stream is a run or manifest piece;
// after a rebuild the counts wait for the first manifest named since.
func CheckMetaLive(l *Log) error {
	if l.pinnedLSN != 0 {
		return nil
	}
	want := make([]uint32, l.sb.SegmentCount)
	l.pieces.coverage(want)
	for s := uint32(1); s < l.sb.SegmentCount; s++ {
		if u := l.usage[s]; u.State == SegmentUsed && l.streams[s] == Meta && u.Live != want[s] {
			return fmt.Errorf("metadata segment %d counts %d live blocks, its live pieces touch %d", s, u.Live, want[s])
		}
	}
	return nil
}

// LivePieces is how many blocks of segment s live metadata pieces touch.
func LivePieces(l *Log, s uint32) uint32 {
	if l.streams[s] != Meta {
		return 0
	}
	return l.usage[s].Live
}

// HoldsLivePiece reports whether ref is among the pieces the log counts live.
func HoldsLivePiece(l *Log, ref BlobRef) bool { return l.pieces.holds(ref) }

// ChunkUsageOf is SegmentUsageOf with the live blocks of metadata segments left out: those count
// the pieces still needed, which an open recounts from the ones its owner reads.
func ChunkUsageOf(l *Log) []SegmentUsage {
	rows := l.usageRows(0)
	for i := range rows {
		if l.streams[rows[i].Segment] == Meta {
			rows[i].Live = 0
		}
	}
	return rows
}

// FreeSegment stands in for the cleaner freeing segment s: its row turns free for the next
// checkpoint's edit, and reuse lets a round open it again at once.
func FreeSegment(l *Log, s uint32, reuse bool) {
	l.usage[s] = SegmentUsage{}
	l.changed[s/64] |= 1 << (s % 64)
	if reuse {
		l.free[s/64] |= 1 << (s % 64)
	}
}

// NextSeqOf is the NextSeq a checkpoint begun now would record.
func NextSeqOf(l *Log) uint64 { return l.durableSeq }

// TakeNextSeqAtBegin plants the bug of recording the log's next sequence number when a
// checkpoint begins as its NextSeq, which counts segments rounds in flight have opened.
func TakeNextSeqAtBegin(l *Log) { l.seqAtBegin = true }

// StartRounds starts the rounds a freed segment makes room for, as the cleaner will once it frees one.
func StartRounds(l *Log, ctx *core.Context, out *Output) { l.startRounds(ctx, out) }

// HeldBytes is the bytes of records after the newest manifest that count toward the hold behind a checkpoint.
func HeldBytes(l *Log) uint64 { return l.heldBytes }

// ReplayPerStream plants the bug of reading each stream, not each lane, from the last of its
// segments whose first record is at or before the first to replay.
func ReplayPerStream(r *Recovery) { r.perStream = true }

// SkipMergeLanes plants the bug of leaving merge lanes out of replay.
func SkipMergeLanes(r *Recovery) { r.skipMerges = true }

// StopEarly plants the bug of reporting the LSN before the last one replay delivered.
func StopEarly(r *Recovery) { r.stopEarly = true }

// ReplayPastGaps plants the bug of delivering a record past a missing LSN instead of ending the log there.
func ReplayPastGaps(r *Recovery) { r.pastGaps = true }

// TrustTorn plants the bug of never asking a record behind a lost one whether its data landed.
func TrustTorn(r *Recovery) { r.trustTorn = true }

// DeafToMarks plants the bug of taking no mark's word that the log's last record is lost.
func DeafToMarks(r *Recovery) { r.deafToMarks = true }

// OneWordForAll plants the bug of taking every LSN missing in a row for lost on the word that the first was durable.
func OneWordForAll(r *Recovery) { r.oneWord = true }

// ErasesAtOnce plants the bug of erasing headers past the end before the marks in doubt are flushed.
func ErasesAtOnce(r *Recovery) { r.erasesAtOnce = true }

// PassUnread plants the bug of passing an unreadable block behind any lost record, one of Raft entries alone too.
func PassUnread(r *Recovery) { r.passUnread = true }

// ForgetKept plants the bug of erasing the header that alone proves a record kept with a rotted block.
func ForgetKept(r *Recovery) { r.forgetKept = true }

// TrustsBehind plants the bug of taking a record for the log's that lies behind one from before a start.
func TrustsBehind(r *Recovery) { r.trustsBehind = true }

// ResumesBehind plants the bug of a lane going on in a segment older than one the start set aside.
func ResumesBehind(r *Recovery) { r.resumesBehind = true }

// ZeroesASegment reports whether io, a write, is the write of zeros over a freed slot segment's first block.
func ZeroesASegment(l *Log, io core.IOID) bool {
	return slices.ContainsFunc(l.slots.trims, func(t trimIO) bool { return t.io == io })
}

// HeldRecords is how many records replay holds to read past them.
func HeldRecords(r *Recovery) int { return len(r.held) }

// Unnamed reports that no segment in use names the manifest the log loaded.
func Unnamed(l *Log) bool { return l.unnamed }

// IsOpen reports whether the log has written its first record, from which on it looks a second time at segments nothing waits for.
func (l *Log) IsOpen() bool { return l.opened }

// WaitsForLook reports whether a round, a slot or a checkpoint waits for a second look.
func (l *Log) WaitsForLook() bool {
	_, ok := l.firstFree()
	return l.look.left != nil && (!ok || l.cp != nil && l.cp.ended)
}
