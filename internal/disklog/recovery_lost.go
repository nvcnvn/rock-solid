package disklog

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

const (
	// rereadFor is how long a start goes on reading blocks whose reads failed, rereadEvery apart, before it takes what lies
	// there as lost for good: a link error or a busy drive is over by then. It counts from the first such block, for all of
	// them together, so the time does not grow with their number.
	rereadFor   = core.Tick(2100 * 1000)
	rereadEvery = core.Tick(700 * 1000)
)

// LostFound reports, after every Replayed event, that replay passed LostRecords or Outranked as lost, the first of LSN LSN, or with LSN 0 that
// recovery has blocks to write over and SlotHeads to prove, and that it wrote nothing to the log yet: PassLost goes on to Recovered,
// and Close refuses the log.
const LostFound = RecoveryFailed + 1

// OnlyBlobs reports a lost record whose header shows it held blobs alone, which name no chunk.
func (l *LostRecord) OnlyBlobs() bool {
	return l.Entries != nil && !slices.ContainsFunc(l.Entries, func(e Entry) bool { return e.Kind != EntryBlob })
}

func (r *Recovery) isLost(lsn uint64) bool {
	_, ok := slices.BinarySearchFunc(r.lost, lsn, func(l LostRecord, lsn uint64) int { return cmp.Compare(l.LSN, lsn) })
	return ok
}

// lostUnknown reports a lost record that may have named chunks, over which the disk's word proves no write absent, so a
// block that hides another needs no failure of its own. One of blobs alone leaves the disk's word standing.
func (r *Recovery) lostUnknown() bool {
	return slices.ContainsFunc(r.lost, func(l LostRecord) bool { return r.passUnread || !l.OnlyBlobs() })
}

// Forgets is the error of a block that failed its read and may have held the newest acknowledged record, which the log then ended before
// though a lost record had it open, nil for none; with rounds set, of one that may have held a Raft round. Once LostFound asked, the owner
// opens past the block, which PassLost writes over, only where what it halts or holds in doubt over LostRecords covers what lay there.
// Client writes and rounds go to the hot stream alone, and of its lanes the slot lane takes no round.
func (r *Recovery) Forgets(rounds bool) error {
	may := func(seg uint32) bool {
		lane := r.segs[seg].lane // laneHot also for a segment whose header no read found
		return lane == laneHot || lane == laneSlot && !rounds
	}
	if r.passUnread {
		return nil
	}
	for _, l := range r.unread {
		seg := uint32(l / core.LBA(r.sb.SegmentBlocks))
		i := slices.IndexFunc(r.holes, func(h hole) bool { return h.unread && r.sb.LBA(h.seg, h.block) == l })
		if may(seg) && (i < 0 || r.holes[i].hi > r.durable && r.spare(i)) {
			rule := RuleOutsideRecord
			if slices.Contains(r.headless, seg) {
				rule = RuleHeadBlocks
			}
			return &UnreadError{Rule: rule, LBA: l, Err: r.unreadErr}
		}
	}
	for i := range r.found {
		if f := &r.found[i]; f.unread && f.lsn > r.durable && may(f.segment) {
			return &UnreadError{Rule: RulePastEnd, LBA: r.sb.LBA(f.segment, f.block), Err: r.unreadErr}
		}
	}
	return nil
}

// spare reports whether hole i need not be where the lost record it is used for lay, as another place may have held that one.
func (r *Recovery) spare(i int) bool {
	h := r.holes[i]
	if !h.used {
		return true
	}
	was := slices.Clone(r.holes)
	r.holes[i] = hole{lo: 1}
	other := r.fillHole(h.lost)
	copy(r.holes, was)
	return other
}

// deadHeader is the first block of a record header that every read finds rotted after it landed, and LSN lsn's
// (placeRot): a header of no entries at place at whose checksum is inverted. Past its fields it keeps the bytes of
// was, what lay there, for a person to read.
func deadHeader(was []byte, at Place, lsn uint64) []byte {
	b := make([]byte, core.BlockSize)
	copy(b, was)
	clear(b[:preludeSize])
	copy(b, recordMagic)
	binary.LittleEndian.PutUint16(b[recVersion:], FormatVersion)
	binary.LittleEndian.PutUint16(b[recHeaderBlocks:], 1)
	binary.LittleEndian.PutUint32(b[recOffset:], at.Offset)
	binary.LittleEndian.PutUint64(b[recLogID:], at.LogID)
	binary.LittleEndian.PutUint64(b[recSeq:], at.Seq)
	binary.LittleEndian.PutUint64(b[recLSN:], lsn)
	binary.LittleEndian.PutUint64(b[recDurable:], lsn-1)
	core.PutCRC32C(b[recCRC:], ^recordCRC(b))
	setParity(b, core.BlockSize-sectorSize)
	return b
}

// isDead reports a dead header, by all but the last sector of its block, which a power cut may have kept from landing.
func isDead(img []byte, at Place) bool {
	const end = core.BlockSize - sectorSize
	return bytes.Equal(img[:end], deadHeader(img[:core.BlockSize], at, binary.LittleEndian.Uint64(img[recLSN:]))[:end])
}

// longHeader reports that img, the first block of a record header that named its place, holds bytes of the record in its last sector.
func longHeader(img []byte) bool {
	return img != nil && string(img[:len(recordMagic)]) == recordMagic && binary.LittleEndian.Uint16(img[recHeaderBlocks:]) > 1
}

// landing is what a lane's scan found of an LSN whose header reads, 0 for none.
type landing uint8

const (
	landedWhole landing = iota + 1
	// landedLost is one whose data does not check, so that its loss, which every start finds again, voids the disk's word on what it lacks.
	landedLost
)

// badData notes a hole of the record LSN lsn itself, whose header reads and whose data does not check; ents is its entries when a
// blob block alone is bad. No start that reads the header of one of blobs alone writes over it (PassLost), so a dead header naming
// that one is of a start that did not.
func (r *Recovery) badData(h hole, lsn uint64, ents []Entry) {
	h.lo, h.hi, h.ents, h.read = lsn, lsn, ents, true
	r.holes = append(r.holes, h)
	if l := (LostRecord{LSN: lsn, Entries: ents}); !l.OnlyBlobs() {
		r.landed[lsn] = landedLost
	}
}

// strayDead reports a dead header at a place that did not hold the record it names, which this start found whole, or
// which lies past the record behind the place. An earlier start wrote it over every place that may have held that record,
// and a power cut kept the rest from landing, so what the place did hold no start has told of. One that names an LSN
// before the place's range, not found, is none: a later record of the lane went in front of the place, so this start
// calls that LSN lost, and the place may never have held anything. Nor is one whose record this start finds and loses
// (landedLost), as each start after the one that wrote it does, cut or not.
func (r *Recovery) strayDead(h *hole) bool {
	return h.dead > r.minReplay && (h.dead > h.hi || r.landed[h.dead] == landedWhole)
}

// deadPast reports a dead header that names a lost record past LSN g, and none that names g: g was durable, and no start gave it up. A header past the
// end that rotted after it landed (hole.after) is no such proof, as the start that sees it may erase it, and the next one would not know.
func (r *Recovery) deadPast(g uint64) bool {
	return slices.ContainsFunc(r.holes, func(h hole) bool { return !h.used && h.dead > g && !r.strayDead(&h) }) &&
		!slices.ContainsFunc(r.holes, func(h hole) bool { return h.dead == g })
}

// gaveUp reports that a header which holds no record any more shows a record of LSN g or later was durable: a dead one that a start took
// it for that, of the LSN it names or, where that lay elsewhere, of the one the place held; and one that rotted after it landed that
// every record its round waited for was (hole.after).
func (r *Recovery) gaveUp(g uint64) bool {
	for i := range r.holes {
		h := &r.holes[i]
		if h.used {
			continue
		}
		proves := max(h.dead, h.after)
		if r.strayDead(h) {
			proves = h.hi
		}
		if proves >= g {
			return true
		}
	}
	return false
}

// deadNames reports a header that holds no record any more and itself proves LSN g or a later one durable: a dead one, or one whose checksum still
// fits (provenLSN), or whose two LSN fields fit each other and the places next to it in its lane. Unlike gaveUp it takes nothing from what a stray one's place
// may have held, a round never acknowledged perhaps, nor from two fields that fit each other alone: the disk it has refused did lose a record.
func (r *Recovery) deadNames(g uint64) bool {
	return slices.ContainsFunc(r.holes, func(h hole) bool {
		return !h.used && (h.dead >= g || h.after >= g && (h.proven || h.lo <= h.rot && h.rot <= h.hi))
	})
}

// again has lane s read block pos of seg from the disk again before its scan believes img, what it read there: once, as
// past the last header it finds the lane writes over what there is, and every rereadEvery until the start's rereadFor is
// spent when the read failed (unread) or a second one gave other bytes. The same bad bytes twice are what the disk holds.
// Past rereadFor only a read from before its end, which another lane's wait may have left, is tried again, and once, as each
// try of a real drive may take seconds.
func (r *Recovery) again(ctx *core.Context, s int, seg, pos uint32, img []byte, unread bool, out *Output) bool {
	st, win, lba, sum := &r.lanes[s], &r.win[s], r.sb.LBA(seg, pos), core.CRC32C(img)
	first := st.reread != lba
	wait := unread || !first && sum != st.sum
	st.reread, st.sum = lba, sum
	if wait && r.rereadEnd == 0 {
		r.rereadEnd = ctx.Now + rereadFor
	}
	switch {
	case !wait && !first, wait && win.at >= r.rereadEnd:
		return false
	case wait && ctx.Now < r.rereadEnd:
		st.until = min(ctx.Now+rereadEvery, r.rereadEnd)
		r.armReread(out)
	}
	r.unreadIn(seg, pos, win.start+win.n)
	r.unjudge(seg, pos)
	win.valid = false
	return true
}

// Rereading is a block the start waits to read again, 0 for none.
func (r *Recovery) Rereading() core.LBA {
	for i := range r.lanes {
		if r.lanes[i].until != 0 {
			return r.lanes[i].reread
		}
	}
	return 0
}

func (r *Recovery) armReread(out *Output) {
	var at core.Tick
	for i := range r.lanes {
		if u := r.lanes[i].until; u != 0 && (at == 0 || u < at) {
			at = u
		}
	}
	if at != 0 {
		out.Actions = append(out.Actions, core.Action{Kind: core.ActSetTimer, Timer: TrimTimer, At: at})
	}
}

func (r *Recovery) onTimer(ctx *core.Context, out *Output) {
	if r.phase != recReplay {
		return
	}
	for i := range r.lanes {
		if st := &r.lanes[i]; st.until <= ctx.Now {
			st.until = 0
		}
	}
	r.armReread(out)
	r.pump(ctx, out)
}

func (r *Recovery) isUnread(seg, first, end uint32) bool {
	return slices.ContainsFunc(r.unread, func(l core.LBA) bool { return l >= r.sb.LBA(seg, first) && l < r.sb.LBA(seg, end) })
}

// badBlob is the first blob block of record img at block pos of seg that failed its read or its checksum, and bytes
// that fail its checksum: those read, but for a block that failed its read whose checksum is of the zeros it reads as.
func (r *Recovery) badBlob(h *RecordHeader, img []byte, seg, pos uint32) (block uint32, b []byte) {
	for i := h.writeBlocks(); i < h.Layout.DataBlocks; i++ {
		at := h.Layout.HeaderBlocks + i
		b := img[at*core.BlockSize:][:core.BlockSize]
		fits := core.CRC32C(b) == h.DataCRC(int(i))
		if fits && !r.isUnread(seg, pos+at, pos+at+1) {
			continue
		}
		if b = slices.Clone(b); fits {
			b[0]++
		}
		return pos + at, b
	}
	return pos, nil
}

// PassLost goes on after LostFound. A read of a lost record's header may succeed at a later start, and replaying it then
// would bring back what the owner has told others it does not hold, under writes acknowledged since. So before Recovered,
// each place that may have hidden a lost record past LSN after gets bytes that every start reads as that record lost: a
// dead header, or, where the header is sound and a blob block is not, that block as it was read. A record at or before
// after, the replay LSN of the owner's index, keeps its header, but one no reader needs that did not read and lies in front of such
// a place; so does one of blobs alone, whose owner halts for as long as it is lost. inUse reports that block at is of a record
// the index sends reads to whose header lies at from or later, any block of its header among them. No such place passes for a lost record's: without another for that one,
// PassLost writes nothing and fails. Nor does it write over one past the end of the log, which holds no record the log dropped.
func (r *Recovery) PassLost(ctx *core.Context, after uint64, inUse func(from, at core.LBA) bool, out *Output) error {
	if r.phase != recLost {
		return r.stepErr()
	}
	if l := r.keepInUse(after, inUse); l != 0 {
		return &CorruptError{LSN: l}
	}
	var maybe, places []foundHeader
	for i := range r.holes {
		h := &r.holes[i]
		if h.mark || h.inUse {
			continue // A mark names writes in doubt, which a start that finds the lost record after all must tell of again.
		}
		k := slices.IndexFunc(r.lost, func(l LostRecord) bool {
			return (l.LSN > after || h.ents != nil) && !l.OnlyBlobs() && h.lo <= l.LSN && l.LSN <= h.hi &&
				(l.LSN == h.lost || !h.used && (!h.proven || h.rot == l.LSN))
		})
		if k < 0 && !h.read && h.hi > r.durable {
			// It may hold a record of an LSN the log gives out again, also in front of a mark, and reads well at a later start. None
			// that a reader needs is left here (keepInUse). A dead header keeps the LSN it names while that is lost, as nothing else may stand for it.
			if k = slices.IndexFunc(r.lost, func(l LostRecord) bool { return !l.OnlyBlobs() && l.LSN == h.dead }); k < 0 {
				k = slices.IndexFunc(r.lost, func(l LostRecord) bool { return !l.OnlyBlobs() })
			}
		}
		if k < 0 || r.cfg.Plants.LostReturns || !h.used && slices.ContainsFunc(r.erase, func(f foundHeader) bool { return f.segment == h.seg && f.block == h.block }) {
			continue
		}
		if !h.read {
			places = append(places, foundHeader{segment: h.seg, block: h.block, lsn: r.lost[k].LSN})
		}
		b := h.img
		if h.ents == nil {
			b = deadHeader(h.img, Place{LogID: r.sb.LogID, Seq: r.segs[h.seg].seq, Offset: h.block}, r.lost[k].LSN)
			if bytes.Equal(b, h.img) {
				continue
			}
		}
		f := foundHeader{segment: h.seg, block: h.block, lsn: r.lost[k].LSN, mark: b}
		if h.ents == nil && longHeader(h.img) {
			// What proves this record durable may be its header alone, which its last sector is part of: that one goes over
			// once the first sector says so itself.
			r.deadEnds = append(r.deadEnds, f)
			f.mark = slices.Concat(b[:core.BlockSize-sectorSize], h.img[core.BlockSize-sectorSize:])
		}
		if h.read {
			r.dead = append(r.dead, f)
		} else {
			maybe = append(maybe, f)
		}
	}
	// Once a header that did not read reads well, its record may take in a place right behind it, all that says a record is lost. So one no reader needs is
	// written over too.
	for i := range r.holes {
		h := &r.holes[i]
		j := slices.IndexFunc(places, func(f foundHeader) bool {
			return f.segment == h.seg && f.block > h.block && !r.endsBetween(r.sb.LBA(h.seg, h.block), r.sb.LBA(f.segment, f.block))
		})
		if j < 0 || h.dead != 0 || h.inUse ||
			slices.ContainsFunc(maybe, func(f foundHeader) bool { return f.segment == h.seg && f.block == h.block }) {
			continue
		}
		lsn := places[j].lsn
		maybe = append(maybe, foundHeader{segment: h.seg, block: h.block, lsn: lsn, mark: deadHeader(h.img, Place{LogID: r.sb.LogID, Seq: r.segs[h.seg].seq, Offset: h.block}, lsn)})
	}
	for _, f := range r.asks {
		if (f.hi > r.durable || r.lostIn(f, after)) && !r.readsTo(f.segment, f.block, after, inUse) {
			r.erase = append(r.erase, f)
		}
	}
	sure := len(r.dead)
	r.dead = append(r.dead, maybe...)
	r.settle(ctx, sure, out)
	return nil
}

// lostIn reports a lost record past LSN after that place f may have held, which a dead header at another place now stands for.
func (r *Recovery) lostIn(f foundHeader, after uint64) bool {
	return slices.ContainsFunc(r.lost, func(l LostRecord) bool { return l.LSN > after && !l.OnlyBlobs() && l.LSN <= f.hi })
}

// keepInUse has each hole whose place the owner's index, which holds what the log wrote up to LSN after, or the loaded manifest still sends reads
// to hide no newer record, and finds the lost record it was used for another place. It is the first LSN left with none, 0 for none.
func (r *Recovery) keepInUse(after uint64, inUse func(from, at core.LBA) bool) uint64 {
	var moved []uint64
	for i := range r.holes {
		h := &r.holes[i]
		if h.read || h.mark {
			continue
		}
		lo, hi := h.lo, min(h.hi, after)
		if lsn := r.pieceAt(h.seg, h.block); lsn != 0 {
			lo, hi = lsn, lsn
		} else if lo > after && !r.pieces.touches(h.seg, h.block) || !r.readsTo(h.seg, h.block, after, inUse) {
			continue
		} else if at := r.sb.LBA(h.seg, h.block); !inUse(at, at) {
			hi = 0 // Data of a record whose header was not found, so no header.
		} else if h.rot == h.lost || h.rot == 0 && !h.failed && len(h.img) >= core.BlockSize && r.shownLSN(h.img) == h.lost {
			hi = max(hi, h.lost) // The index may hold records newer than after too, and this damaged header itself reads as the lost one's.
		}
		h.inUse, h.lo, h.hi = true, lo, hi
		if h.used && (h.lost < lo || h.lost > hi) {
			moved = append(moved, h.lost)
			h.used, h.own, h.lost = false, false, 0
		}
	}
	for _, l := range moved {
		if !r.fillHole(l) {
			return l
		}
	}
	r.resumeLanes()
	return 0
}

// readsTo reports that the owner's index, of LSN after, the manifest or a run it names sends reads to a block of seg.
func (r *Recovery) readsTo(seg, block uint32, after uint64, inUse func(from, at core.LBA) bool) bool {
	return r.pieces.touches(seg, block) || !r.openedPast(seg, after) && inUse(r.sb.LBA(seg, 1), r.sb.LBA(seg, block))
}

// openedPast reports a segment whose first record is newer than LSN after, so that what an index of that LSN says of it is of an earlier use.
func (r *Recovery) openedPast(seg uint32, after uint64) bool {
	info := &r.segs[seg]
	return info.hasFirst() && info.first.lsn > after
}

// pieceAt is the LSN of the record at a block of seg that this start read a piece of the manifest or of a run it names from, 0 for none.
func (r *Recovery) pieceAt(seg, block uint32) uint64 {
	at := func(p BlobRef) bool { return p.Segment == seg && p.Block == block }
	if i := slices.IndexFunc(r.blobs, at); i >= 0 {
		return r.blobs[i].LSN
	}
	for _, c := range r.chain {
		if i := slices.IndexFunc(c.pieces, at); i >= 0 {
			return c.pieces[i].LSN
		}
	}
	return 0
}

// settle writes what recovery changes past the end of the log and over lost records: first the marks in doubt and the dead
// headers, and once they are flushed the erasures, then syncs it. A dropped record that failed a block puts those after
// it in doubt at every start while its header lies there, so a power cut may not land its erasure and not their marks.
// The last sector of a dead header over a long one (deadEnds) follows once its first is flushed.
// The first sure of them lie where this start read the header of the lost record, and are flushed before those that lie where it only may have:
// a power cut that landed one of these alone would leave the record to read well beside a dead header naming it (strayDead).
// The headers set right go first of all: a mark changes the first sector and the parity of a header, and landing in part over one with another
// sector damaged it would leave a header no start can read, and its writes neither replayed nor in doubt.
func (r *Recovery) settle(ctx *core.Context, sure int, out *Output) {
	r.healing = r.healHeaders()
	r.phase = recErase
	r.markQueue = append(r.markQueue[:0], r.dead...)
	r.eraseLeft = 0
	for _, f := range r.erase {
		if f.mark != nil {
			r.markQueue = append(r.markQueue, f)
		} else {
			r.eraseLeft++
		}
	}
	r.marksLeft = nil
	if sure > 0 && sure < len(r.dead) {
		r.markQueue, r.marksLeft = r.markQueue[:sure:sure], [][]foundHeader{r.markQueue[sure:]}
	}
	if len(r.deadEnds) > 0 {
		r.marksLeft = append(r.marksLeft, r.deadEnds)
	}
	if len(r.healing) > 0 {
		if len(r.markQueue) > 0 {
			r.marksLeft = slices.Insert(r.marksLeft, 0, r.markQueue)
		}
		r.markQueue = slices.Clone(r.healing)
	}
	r.writeMarks(ctx, out)
}

// marksSynced goes on after a flush of marks.
func (r *Recovery) marksSynced(ctx *core.Context, out *Output) {
	r.markQueue = nil
	if len(r.marksLeft) > 0 {
		r.markQueue, r.marksLeft = r.marksLeft[0], r.marksLeft[1:]
	}
	r.writeMarks(ctx, out)
}

func (r *Recovery) writeMarks(ctx *core.Context, out *Output) {
	if len(r.markQueue) > 0 {
		r.writeMark(ctx, out)
		return
	}
	r.eraseRest(ctx, out)
}

// eraseRest erases each header that takes no mark, then syncs the log.
func (r *Recovery) eraseRest(ctx *core.Context, out *Output) {
	if r.eraseLeft == 0 {
		r.issue(ioEraseSync, 0, core.Action{Kind: core.ActDiskFsync}, out)
		return
	}
	zero := r.hdrBufs[0]
	clear(ctx.Pool.Bytes(zero))
	for _, f := range r.erase {
		if f.mark == nil {
			r.overwrite(0, f.segment, f.block, zero, out)
		}
	}
}

func (r *Recovery) finish(out *Output) {
	r.phase = recDone
	out.Events = append(out.Events, Event{Kind: Recovered, LSN: r.durable})
}

// Overwritten is each block PassLost wrote over, with the LSN of a lost record: the first block of a place that may have held it or, past the
// log's end, a newer one.
func (r *Recovery) Overwritten() (at []LostAt) {
	for _, f := range r.dead {
		at = append(at, LostAt{LSN: f.lsn, LBA: r.sb.LBA(f.segment, f.block)})
	}
	return at
}

// GivenUp is Overwritten and every dead header an earlier start left that this one found, but for those of a record it
// found whole elsewhere.
func (r *Recovery) GivenUp() []LostAt {
	gone := slices.DeleteFunc(slices.Clone(r.gone), func(l LostAt) bool { return r.landed[l.LSN] == landedWhole })
	return append(gone, r.Overwritten()...)
}

// LostAt is a block that may have held lost record LSN.
type LostAt struct {
	LSN uint64
	LBA core.LBA
}
