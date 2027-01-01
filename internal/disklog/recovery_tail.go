package disklog

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

type foundHeader struct {
	segment uint32
	block   uint32
	lsn     uint64
	repeat  bool
	// headerless is set for a record under no segment header of its own.
	headerless, unread bool
	// aside is set for a whole record replay reached past an LSN it knew no place for.
	aside bool
	// blank is set for a place that read as no header, as the end of a lane does.
	blank bool
	// shows is the LSN a header there that did not decode shows it had (shownLSN).
	shows uint64
	// hi is the newest LSN a record at a place recovery may erase may have, 0 where nothing bounds it yet.
	hi uint64
	// mark is the record's header marked, which recovery writes in place of erasing it.
	mark []byte
	// proof is the header marked in doubt: endReplay writes it when the header names an LSN durable, of a lost record or of
	// one kept with a rotted block, that nothing else the log keeps proves.
	proof []byte
	// later is the header marked in doubt, of a record replay dropped with no doubt: endReplay writes
	// it when a mark the scan of a segment read in full finds puts the record in doubt after all (doubtLater).
	later []byte
	// head is the header's block, of a header block to write back that a lane's scan judged.
	head uint32
	// parity reports that the mark's parity sector, in the last block of a header longer than one, is written.
	parity bool
	// ents is the record's writes.
	ents []Entry
}

type tailRecord struct {
	seg uint32
	lsn uint64
	end uint32
}

// scannedRecord is a record found in a segment read in full, of its use of sequence seq.
type scannedRecord struct {
	tailRecord
	seq uint64
}

type laneScan struct {
	segs      []uint32
	i         int
	pos       uint32
	searching bool
	lastLSN   uint64
	known     uint64 // what the record of lastLSN proves durable
	done      bool
	hasHead   bool
	head      DecodedRecord
	headSeg   uint32
	headBlock uint32
	headImg   []byte
	ents      []Entry
	tail      []tailRecord
	// passed is the LSNs of the marks in doubt the scan passed.
	passed []uint64
	// reread is the block the scan read again last, sum of what it read there, and until when it waits to read it next.
	reread core.LBA
	sum    uint32
	until  core.Tick
	// laterFirst is laterFirsts of segs.
	laterFirst []uint64
}

// take puts the next record in LSN order into the chain, or past its end.
func (r *Recovery) take(ctx *core.Context, d *DecodedRecord, seg, block uint32, merge, torn bool, out *Output) {
	lsn := d.Record.LSN
	for g, first := r.expected, r.expected; g < lsn && !r.gapped && (r.vouched(g) || r.gaveUp(g) || r.oneWord && r.vouched(first)) && r.fillHole(g); g++ {
		r.lose(g, g+1)
		r.expected++
	}
	if torn && lsn == r.expected && r.deadPast(lsn) {
		torn = false // Its data rotted, or a sector of its header, and a start before replayed it so.
	}
	switch {
	case d.Record.Durable < r.known || r.behindUnseen(seg, block):
		r.disown(d, seg, block)
		return
	case torn && !r.gapped && lsn == r.expected && r.gaveUp(lsn):
		// In doubt, it would end the log before a record that an earlier start's dead header hides.
		r.holes = append(r.holes, hole{seg: seg, block: block, img: d.marked(recordMagic)[:core.BlockSize], lo: lsn, hi: lsn, used: true, lost: lsn, own: true, read: true})
		r.leaveSlots(d)
		r.landed[lsn] = landedLost
		r.lose(lsn, lsn+1)
		r.expected++
		return
	case torn || r.gapped:
	case lsn == r.expected:
		r.learn(d)
		r.keep(d, seg, block)
		r.count(d, seg)
		r.noteAside(d, seg, block)
		if !merge {
			r.deliver(d, seg, block, out)
		}
		r.expected++
		return
	case lsn < r.expected && d.rebuilt:
		r.disown(d, seg, block)
		return
	case lsn < r.expected:
		r.fail(ctx, &CorruptError{LSN: lsn}, out)
		return
	case r.pastGaps:
		r.learn(d)
		r.keep(d, seg, block)
		r.count(d, seg)
		r.noteAside(d, seg, block)
		if !merge {
			r.deliver(d, seg, block, out)
		}
		r.expected = lsn + 1
		return
	}
	mark := r.doubt(d, torn || d.unread)
	if r.cfg.Plants.DoubtInMemory {
		mark = nil
	}
	r.leaveSlots(d)
	f := foundHeader{segment: seg, block: block, lsn: lsn, mark: mark, ents: appendDoubt(nil, d.Entries), aside: !torn && !d.rot && !d.unread && !r.gapped}
	r.gapped = !r.pastGaps
	f.proof = d.marked(doubtMagic)
	if mark == nil && !r.cfg.Plants.DoubtInMemory {
		f.later = f.proof
	}
	r.found = append(r.found, f)
}

// hole is a place in segment seg a lane's scan read no record at, an unreadable block or a header
// that failed to decode, which may hide a lost record: one of LSN lo to hi, between the lane's
// records around it.
type hole struct {
	lane   int
	seg    uint32
	lo, hi uint64
	used   bool
	// lost is the LSN fillHole used the hole for, and own whether a rotted header proved that one durable. block is the
	// place's first block, or with ents the blob block that failed, and img what it read as, nil when its read failed.
	lost  uint64
	own   bool
	block uint32
	img   []byte
	// unread is set for a block whose read failed where the scan looked for a header.
	unread bool
	// read is set for a record whose header reads, LSN lo's, and whose data does not, and mark for one an earlier start marked in doubt.
	read, mark bool
	// failed is set for a header a block of which failed its read, so that the disk may hold it whole.
	failed bool
	// inUse is set for a place the owner's index or the manifest sends reads to, which recovery leaves as it is.
	inUse bool
	// rot is the LSN of the header that failed here when its first sector rotted after it landed, else 0: the one it
	// had when proven, else as it reads.
	rot    uint64
	proven bool
	// first, unless 0, is the first of the commit_depth LSNs that header may have had, when it reads one it cannot have
	// had.
	first uint64
	// after is the LSN that header names durable: its round went out only then.
	after uint64
	// dead, unless 0, is the lost LSN the dead header here names.
	dead uint64
	// ents is the entries of the record here whose header checked and a blob block failed, else nil.
	ents []Entry
}

// blobLost is the entries of a record whose header checked and a blob block failed (err), a copy,
// nil for any other.
func blobLost(d *DecodedRecord, err error) []Entry {
	if !errors.Is(err, ErrBadChecksum) {
		return nil
	}
	return slices.Clone(d.Entries)
}

// lose passes LSNs g to before lsn as lost, each with its header's entries when a hole here holds them.
func (r *Recovery) lose(g, lsn uint64) {
	for ; g < lsn; g++ {
		l := LostRecord{LSN: g}
		if i := slices.IndexFunc(r.holes, func(h hole) bool { return h.lo == g && h.hi == g && h.ents != nil }); i >= 0 {
			l.Entries = r.holes[i].ents
			for _, f := range r.found {
				if f.lsn == g && f.segment == r.holes[i].seg {
					r.keepRebuilt(f.segment, f.block)
				}
			}
		}
		r.lost = append(r.lost, l)
	}
}

// rotted reports a header of missing LSN g whose first sector rotted after it landed.
func (r *Recovery) rotted(g uint64) bool {
	for i := range r.holes {
		if r.rottedAt(&r.holes[i], g) {
			return true
		}
	}
	return false
}

// rottedAt reports that the header that failed at h rotted and was missing LSN g's, or may have been: one whose LSN no
// checksum proves is taken for g's when it reads g, or an LSN it cannot have had and can have had g, as a loss reported
// for a round that was in flight costs a refill, and a lost one unreported an acknowledged write. It cannot have had g
// when it names an older LSN durable than a record before g does.
func (r *Recovery) rottedAt(h *hole, g uint64) bool {
	if h.used && (h.own || h.lost == g) {
		return h.own && h.lost == g
	}
	if r.strayDead(h) {
		return !h.used && h.lo <= g && g <= h.hi && r.landed[g] == 0
	}
	return h.rot == g || h.first > r.keptDurable && h.first <= g && g-h.first < uint64(r.cfg.CommitDepth) &&
		!slices.ContainsFunc(r.found, func(f foundHeader) bool { return f.lsn == g })
}

// provenLSN is the LSN record header hdr, which failed to decode, had when it landed, and the LSN it named durable, 0 if
// that does not show: it checks against the checksum it holds with that LSN, or with that LSN as it reads and another
// durable one, so that field alone rotted, which a torn header does not. A round goes out only once the one depth before
// it is durable, so a header naming LSN d durable has one of the depth LSNs after d.
func provenLSN(hdr []byte, depth uint64) (lsn, durable uint64) {
	c := slices.Clone(hdr)
	checks := func(lsn, durable uint64) bool {
		binary.LittleEndian.PutUint64(c[recLSN:], lsn)
		binary.LittleEndian.PutUint64(c[recDurable:], durable)
		return core.GetCRC32C(c[recCRC:]) == recordCRC(c)
	}
	lsn, durable = binary.LittleEndian.Uint64(hdr[recLSN:]), binary.LittleEndian.Uint64(hdr[recDurable:])
	for n := uint64(1); n <= depth; n++ {
		if checks(durable+n, durable) {
			return durable + n, durable
		}
		if n <= lsn && checks(lsn, lsn-n) {
			return lsn, lsn - n
		}
	}
	return 0, 0
}

// shownLSN is the LSN of the record header at the start of img, which failed to decode, as its checksum proves it or the LSN it names durable fits
// it, 0 where neither does.
func (r *Recovery) shownLSN(img []byte) uint64 {
	depth := uint64(r.cfg.CommitDepth)
	hdr := img[:min(len(img), int(binary.LittleEndian.Uint16(img[recHeaderBlocks:]))*core.BlockSize)]
	if len(hdr) == 0 {
		return 0
	}
	if lsn, _ := provenLSN(hdr, depth); lsn != 0 {
		return lsn
	}
	lsn := binary.LittleEndian.Uint64(hdr[recLSN:])
	if lsn-binary.LittleEndian.Uint64(hdr[recDurable:])-1 >= depth {
		return 0
	}
	return lsn
}

// decodeHeader is DecodeHeader where a header that fails its checksum is judged by its first
// sector (decodeSectorHeader), which it does not rebuild; rot is its LSN when that sector rotted after it landed.
func decodeHeader(img []byte, at Place, blocksLeft uint32, entries []Entry) (h RecordHeader, rot uint64, err error) {
	b, err := soundHeader(img, func(h []byte) bool { return placeOf(h) == at }, true)
	if err == nil {
		h, err = parseHeader(b, at, blocksLeft, entries)
	}
	if err == nil && slices.ContainsFunc(h.Entries, func(e Entry) bool { return e.BlobKind > BlobManifestPiece }) {
		err = ErrBadVersion
	}
	if !errors.Is(err, ErrBadChecksum) {
		return h, 0, err
	}
	h, rotted, err := decodeSectorHeader(img, at, blocksLeft, entries)
	if rotted {
		rot = h.Record.LSN
	}
	return h, rot, err
}

// placeRot is the LSN of the record header at place at in img whose first sector rotted after it landed, which a
// torn write, landing the sector whole or not at all, cannot leave: 0 for any other, and for a mark in doubt, which
// lies outside the LSN chain (HeaderRotUnseen: always 0). A sector that still names the place, with this format's
// record magic, was written for it, so a header that fails there (sectorRotted) rotted; the LSN is as it reads, which
// rottedAt judges. One that no longer names the place rotted there if, with its magic, version, length and place
// set back, its first block checks against the checksum it holds, which what lay there before, a header, chunk data,
// a header of another place or a header torn past its first sector, does not.
func (r *Recovery) placeRot(img []byte, at Place, blocksLeft uint32) uint64 {
	if r.cfg.Plants.HeaderRotUnseen || len(img) < core.BlockSize {
		return 0
	}
	c := make([]byte, core.BlockSize)
	copy(c, img)
	if _, named := r.candidate(c, at.Offset, at.Seq, false); named && string(c[:len(recordMagic)]) == recordMagic {
		if sectorRotted(c) {
			return binary.LittleEndian.Uint64(c[recLSN:])
		}
		return 0
	}
	copy(c, recordMagic)
	binary.LittleEndian.PutUint16(c[recVersion:], FormatVersion)
	binary.LittleEndian.PutUint16(c[recHeaderBlocks:], 1)
	binary.LittleEndian.PutUint32(c[recOffset:], at.Offset)
	binary.LittleEndian.PutUint64(c[recLogID:], at.LogID)
	binary.LittleEndian.PutUint64(c[recSeq:], at.Seq)
	if _, err := checkedHeader(c); err == nil {
		if h, err := parseHeader(c, at, blocksLeft, nil); err == nil {
			return h.Record.LSN
		}
	}
	return 0
}

// sectorRotted reports that the record header in the first sector of c, which failed to decode, fails within that
// sector: an entry there fails to decode, the entries' data blocks disagree with the count the sector holds, or the
// whole header lies in the sector. A header whose entries or checksums run past the sector may be torn.
func sectorRotted(c []byte) bool {
	var es []Entry
	pos := preludeSize
	for range binary.LittleEndian.Uint32(c[recEntries:]) {
		if pos >= sectorSize {
			return false
		}
		k := entrySize(EntryKind(c[pos]))
		if k == 0 {
			return true
		}
		if pos+k > sectorSize {
			return false
		}
		var e Entry
		if _, err := decodeEntry(c[pos:pos+k], &e); err != nil {
			return true
		}
		pos += k
		es = append(es, e)
	}
	lay, err := LayoutOf(es)
	return err != nil || lay.DataBlocks != binary.LittleEndian.Uint32(c[recDataBlocks:]) || lay.HeaderBytes <= sectorSize
}

// badHeader notes a record header at block pos of lane s's segment seg that failed to decode: a hole,
// one reading LSN rot when its first sector rotted after it landed (0 if not), and a half header to erase
// past the end of the log. img is what the lane read there.
func (r *Recovery) badHeader(s int, seg, pos uint32, rot uint64, img []byte) {
	h := hole{lane: s, seg: seg, block: pos, img: slices.Clone(img[:core.BlockSize]), lo: r.lanes[s].lastLSN + 1, hi: r.newestAt(s, seg, pos), rot: rot}
	if p, ok := peekRecord(img); ok {
		h.failed = r.isUnread(seg, pos, pos+min(p.headerBlocks, r.maxHeader))
	}
	// Two fields of a header that fails its checksum prove something where they fit each other alone.
	if durable := binary.LittleEndian.Uint64(img[recDurable:]); rot-durable-1 < uint64(r.cfg.CommitDepth) {
		h.after = durable
	}
	if _, named := r.candidate(img, pos, r.segs[seg].seq, false); named && string(img[:len(recordMagic)]) == recordMagic && !r.cfg.Plants.HeaderRotUnseen {
		hdr, depth := img[:min(len(img), int(binary.LittleEndian.Uint16(img[recHeaderBlocks:]))*core.BlockSize)], uint64(r.cfg.CommitDepth)
		first := binary.LittleEndian.Uint64(img[recDurable:]) + 1
		if isDead(img, Place{LogID: r.sb.LogID, Seq: r.segs[seg].seq, Offset: pos}) {
			h.proven, h.dead = true, binary.LittleEndian.Uint64(img[recLSN:])
			r.gone = append(r.gone, LostAt{LSN: h.dead, LBA: r.sb.LBA(seg, pos)})
		} else if lsn, durable := provenLSN(hdr, depth); lsn != 0 {
			h.rot, h.after, h.proven = lsn, durable, true
		} else if sectorRotted(hdr) && (rot < first || rot-first >= depth) {
			h.first = first
		}
	}
	r.holes = append(r.holes, h)
	r.halves = append(r.halves, foundHeader{segment: seg, block: pos, hi: h.hi, shows: r.shownLSN(img)})
}

// openHole is the hi of a hole no header after it in its lane bounds yet.
const openHole = math.MaxUint64

// newestAt is the hi of a hole at block pos of lane s's segment seg. The manifest's table names the newest record a segment it lists held, set as that
// record retired. While the scan has not met that one, the place right behind the last record found is of it or of an older one, so
// of no LSN lost elsewhere since; behind a mark of a later LSN, it met or missed that one. Nothing bounds a place found by a search: a newer record may lie there, behind one that is gone.
func (r *Recovery) newestAt(s int, seg, pos uint32) uint64 {
	info, st, next := &r.segs[seg], &r.lanes[s], uint32(1)
	if n := len(st.tail); n > 0 && st.tail[n-1].seg == seg {
		next = st.tail[n-1].end
	}
	past := slices.ContainsFunc(st.passed, func(m uint64) bool { return m > info.newest })
	if !info.listed || info.newest <= st.lastLSN || past || pos != next {
		return openHole
	}
	return info.newest
}

// placeHoles bounds the holes of lane s whose LSN did not read by the header found after them, of LSN lsn, as LSNs rise along a lane.
func (r *Recovery) placeHoles(s int, lsn uint64) {
	for i := range r.holes {
		if h := &r.holes[i]; h.lane == s && !h.mark && !h.read {
			h.hi = min(h.hi, lsn-1)
		}
	}
}

// standsFor reports an unused dead header of LSN g, behind no record more than past LSNs after g: that far replay holds records to find one (waits), so
// that a start which took it, and wrote over g's own place, leaves it where each later one finds it too.
func (h *hole) standsFor(g, past uint64) bool {
	return h.dead == g && !h.used && h.lo <= g+past+1
}

// rank orders the holes that may hide missing LSN m: a header proven to have had it, one that rotted and may have, one
// that names no LSN, one that names another.
func (r *Recovery) rank(h *hole, m uint64) int {
	switch rotted := r.rottedAt(h, m); {
	case rotted && h.proven && h.rot == m:
		return 0
	case rotted:
		return 1
	case h.rot == 0:
		return 2
	}
	return 3
}

// fillHole uses for lost LSN g a hole placed to hide it, the one likeliest to have (rank), and reports whether there is
// one: a hole elsewhere in the log hides no record of g. One used for another LSN counts when that one has a further
// hole to go to, so the order the LSNs are taken in leaves none without.
func (r *Recovery) fillHole(g uint64) bool { return r.fill(g, r.rotted(g), make([]bool, len(r.holes))) }

// fill is fillHole for an LSN a rotted header proves durable if own is set; asked is the used holes tried already.
func (r *Recovery) fill(g uint64, own bool, asked []bool) bool {
	best, rank := -1, 0
	for i := range r.holes {
		if h := &r.holes[i]; !h.used && h.lo <= g && g <= h.hi {
			if n := r.rank(h, g); best < 0 || n < rank {
				best, rank = i, n
			}
		}
	}
	for i := 0; best < 0 && i < len(r.holes); i++ {
		if h := &r.holes[i]; h.lo <= g && g <= h.hi && !asked[i] {
			asked[i] = true
			if r.fill(h.lost, h.own, asked) {
				best = i
			}
		}
	}
	if best < 0 {
		// A start took g for lost at a place that, as more reads now show, did not hold it, and wrote over the place that did. It stands for g alone.
		if best = slices.IndexFunc(r.holes, func(h hole) bool { return h.standsFor(g, r.holdPast()) }); best < 0 {
			return false
		}
	}
	h := &r.holes[best]
	h.used, h.lost, h.own = true, g, own
	return true
}

// wasHeader reports whether a first block that does not decode was the header of segment index of log logID:
// rot left its log ID, or its index with its magic or, in both its copies, with the zeros between them, as one or two
// damaged bits leave. Any other holds what was there before a header, such as the chunk data of a slot, whose segment reads
// free only once its TRIM's zeros are flushed, and which may start with the magic or hold only zeros past a
// short preamble. A header a power cut drops leaves it so under a round in flight's record, which is then no
// sign of damage.
func wasHeader(b []byte, logID uint64, index uint32) bool {
	return binary.LittleEndian.Uint64(b[sgLogID:]) == logID || binary.LittleEndian.Uint32(b[sgIndex:]) == index &&
		(string(b[:len(segmentMagic)]) == segmentMagic ||
			isZero(b[segmentHeaderSize:core.BlockSize-sectorSize]) && binary.LittleEndian.Uint32(b[core.BlockSize-sectorSize+sgIndex:]) == index)
}

// Quarantined is the segments the manifest's table quarantines, or whose damaged header covers records before the replay point; group commit does not open them.
func (r *Recovery) Quarantined() []uint32 { return r.quarantined }

// Erased is the number of record headers past the durable end that recovery erased.
func (r *Recovery) Erased() (n int) {
	for _, f := range r.erase {
		if !f.blank {
			n++
		}
	}
	return n
}

// Headerless is the LSN of the first record recovery dropped as a round in flight with no header of
// its segment before it, 0 for none: a power cut leaves that, and so does damage to a header that
// landed, whose round may have been acknowledged. Recovery marks such a record in place of erasing it,
// so one after a recovery cut short still names it, until the log has gone on past its LSN.
func (r *Recovery) Headerless() (lsn uint64) {
	var dropped []uint64
	for _, m := range r.headerless {
		dropped = append(dropped, m.lsn)
	}
	for _, f := range r.erase {
		if f.headerless {
			dropped = append(dropped, f.lsn)
		}
	}
	for _, l := range dropped {
		if l > r.filled && (lsn == 0 || l < lsn) {
			lsn = l
		}
	}
	return lsn
}

// endReplay applies the rules of docs/design/disk-recovery.md. A segment header decodes
// by its first sector, which a torn write leaves whole or as it was, and a damaged one over records
// past the replay point is damage. The first missing LSN g ends the log only if no record header
// names g or later durable, every record header found past it lies within the commit_depth
// rounds that can be in flight, and no durable manifest lies past it; the manifest's LSN is past every LSN its usage table lists, so
// replay cannot miss a record of a segment the table lists without ending before it.
func (r *Recovery) endReplay(ctx *core.Context, out *Output) {
	r.dropPastBlanks()
	for g := r.expected; (r.vouched(g) || r.gaveUp(g)) && r.fillHole(g); g++ {
		// Whole, and set aside behind an LSN whose place a lane's scan found only later, it is no lost record.
		if slices.ContainsFunc(r.found, func(f foundHeader) bool { return f.lsn == g && f.aside }) {
			r.fail(ctx, &CorruptError{LSN: g}, out)
			return
		}
		r.lose(g, g+1)
		r.expected++
	}
	if lba, hides := r.scanHides(); hides {
		r.fail(ctx, &UnreadError{Rule: RuleOutsideRecord, LBA: lba, Err: r.unreadErr}, out)
		return
	}
	if len(r.unread) > 0 && !r.lostUnknown() {
		r.fail(ctx, r.unreadError(), out)
		return
	}
	var damaged, repeated uint64
	for _, f := range r.found {
		info := &r.segs[f.segment]
		if info.state != segQuarantined && (info.state != segSuspect || !info.damaged && !info.listed) {
			if f.repeat && (repeated == 0 || f.lsn < repeated) {
				repeated = f.lsn
			}
			continue
		}
		if f.lsn > r.minReplay && (damaged == 0 || f.lsn < damaged) {
			damaged = f.lsn
		}
		info.state = segQuarantined
		info.newest = max(info.newest, f.lsn)
	}
	g := r.expected
	switch {
	case damaged != 0:
		r.fail(ctx, &CorruptError{LSN: damaged}, out)
		return
	case repeated != 0:
		r.fail(ctx, &CorruptError{LSN: repeated}, out)
		return
	case r.maxKnown >= g+uint64(r.cfg.CommitDepth) || r.maxDurable >= g || r.manifestPos.LSN >= g || r.deadNames(g):
		r.fail(ctx, &CorruptError{LSN: g}, out)
		return
	}
	// A record from before a start is said to be lost where it lies. One that such records name durable and that lies nowhere is acknowledged, and nobody is told.
	for lsn := g; lsn <= r.unseenDurable; lsn++ {
		if _, ok := r.landed[lsn]; !ok {
			r.fail(ctx, &CorruptError{LSN: lsn}, out)
			return
		}
	}
	if l := r.unprovenLost(); l != 0 && !r.markProof(l) {
		if len(r.unread) > 0 {
			r.fail(ctx, r.unreadError(), out)
			return
		}
		r.fail(ctx, &CorruptError{LSN: l}, out)
		return
	}
	r.proveKept()
	r.durable = g - 1
	if r.stopEarly && r.durable > 0 {
		r.durable--
	}
	if lsn := r.doubtReopened(); lsn != 0 {
		r.fail(ctx, &CorruptError{LSN: lsn}, out)
		return
	}
	r.doubtLater()
	if i := r.dropsUnread(); i >= 0 && !r.lostUnknown() {
		f := r.found[i]
		r.fail(ctx, &UnreadError{Rule: RulePastEnd, LBA: r.sb.LBA(f.segment, f.block), Err: r.unreadErr}, out)
		return
	}
	for _, f := range r.found {
		if info := &r.segs[f.segment]; f.lsn > r.durable && info.state == segSlot {
			// A round in flight opened the segment for records, which it does only once every
			// slot of it was freed: the slots the table or replay name were rewritten since.
			info.state, info.slots = segFree, 0
		}
	}
	for s := range r.segs {
		info := &r.segs[s]
		if info.state == segSuspect && info.listed || info.aside {
			info.state = segQuarantined
		}
		switch info.state {
		case segSuspect:
			info.state = segFree
		case segQuarantined:
			r.quarantined = append(r.quarantined, uint32(s))
		}
	}
	r.freeEmpty()
	r.resumeLanes()
	for _, f := range r.found {
		if f.lsn > r.durable {
			if r.segs[f.segment].state == segSlot {
				panic(fmt.Sprintf("disklog: erasing a record at block %d of slot segment %d, whose slots are in use", f.block, f.segment))
			}
			r.erase = append(r.erase, f)
			switch {
			case f.mark != nil && !f.headerless:
				r.markSegs = append(r.markSegs, f.segment)
				r.markDurable = max(r.markDurable, binary.LittleEndian.Uint64(f.mark[recDurable:]))
			case f.mark != nil:
				r.headerless = append(r.headerless, headerlessMark{lsn: f.lsn, segment: f.segment, durable: binary.LittleEndian.Uint64(f.mark[recDurable:])})
			}
		}
	}
	ends, unknown, kept := r.keptEnds(), r.lostUnknown(), map[core.LBA]bool{}
	for _, h := range r.holes {
		if unknown {
			kept[r.sb.LBA(h.seg, h.block)] = true // PassLost writes over it.
		}
	}
	for _, s := range r.headless {
		if slices.Contains(r.unread, r.sb.LBA(s, 1)) {
			r.halves = append(r.halves, foundHeader{segment: s, block: 1})
		}
	}
	for _, s := range r.headBlank {
		// The newest round may have opened the segment, its record there read as zeros. Beside a lost record it may be a slot segment which that one named.
		if r.segs[s].state == segFree && len(r.lost) == 0 {
			r.halves = append(r.halves, foundHeader{segment: s, block: 1, blank: true})
		}
	}
	for _, f := range r.halves {
		switch state := r.segs[f.segment].state; {
		case state == segSlot || kept[r.sb.LBA(f.segment, f.block)]:
			continue
		case state == segFree:
			r.erase = append(r.erase, f)
			continue
		}
		hi := r.newestBefore(f.segment, f.block)
		if f.hi != 0 {
			hi = min(hi, f.hi)
		}
		f.hi = hi
		// A header past the log's end that did not decode, as a power cut landing part of it or a
		// misread leaves, would read whole again at a later start, as a dropped round's LSN given
		// out again, or completed by a round writing the same bytes over the part that is missing.
		// So would one the drive returned other bytes for and no error, and nothing tells that from the end of a lane.
		// Where the segment's newest record was not found, the place may hold it, or one before it: acknowledged, and not reported lost.
		_, met := ends(f.segment)
		switch past := met || f.shows > r.durable || r.pastNewest(f.segment, f.block); {
		case hi > r.durable && past:
			r.erase = append(r.erase, f)
		case len(r.lost) > 0 && r.segs[f.segment].state != segQuarantined:
			r.asks = append(r.asks, f) // PassLost writes there only beside a record it may have held.
		}
	}
	// What a slot segment is, or whether a reader needs a place beside a lost record, the caller's index says, which LostFound asks before the first write.
	if lsn := r.firstLost(); lsn != 0 || len(r.unproven) > 0 {
		r.phase = recLost
		out.Events = append(out.Events, Event{Kind: LostFound, LSN: lsn})
		return
	}
	r.settle(ctx, 0, out)
}

// freeEmpty frees the segments opened since the manifest that hold no record of the log, so that no lane goes on in one: a checkpoint may call it free, by
// a start that misread its header, and the next start pass over what was written there since. Nor would the lane go on in the segment before while a start
// misreads this header, and be replayed from this one at the next.
func (r *Recovery) freeEmpty() {
	for s := range r.segs {
		if info := &r.segs[s]; info.state == segUsed && !info.listed {
			if next, ok := r.appendable(uint32(s)); ok && next == 1 {
				info.state = segFree
				if info.first.ok && !info.first.doubt {
					r.halves = append(r.halves, foundHeader{segment: uint32(s), block: 1}) // else a rotted header over it reads as damage to the log
				}
			}
		}
	}
}

// resumeLanes has each lane append on in its newest segment, where it may.
func (r *Recovery) resumeLanes() {
	r.resume = make([]cursor, len(r.lanes))
	for s := range r.lanes {
		st := &r.lanes[s]
		if len(st.segs) > 0 && r.segs[st.segs[len(st.segs)-1]].aside {
			continue // As behind maybeOlder: a later start may begin from the older checkpoint again.
		}
		st.segs = slices.DeleteFunc(st.segs, func(seg uint32) bool { return r.segs[seg].state != segUsed })
		if len(st.segs) == 0 {
			continue
		}
		seg := st.segs[len(st.segs)-1]
		if r.segs[seg].unseen != 0 || r.maybeOlder(seg) && !r.resumesBehind {
			continue
		}
		if next, ok := r.appendable(seg); ok {
			r.resume[s] = cursor{segment: seg, seq: r.segs[seg].seq, next: next}
		}
	}
}

// maybeOlder reports that a segment this start set aside may be of seg's lane and newer: a later start that reads its header well replays the
// lane from there, and would miss a record appended to seg now.
func (r *Recovery) maybeOlder(seg uint32) bool {
	info := &r.segs[seg]
	return info.seq < r.nextSeq && slices.ContainsFunc(r.quarantined, func(q uint32) bool { return r.segs[q].newest > info.newest })
}

// appendable reports whether a lane may append to used segment seg past the last record the log keeps there, and
// the block past that record, 1 for none.
func (r *Recovery) appendable(seg uint32) (next uint32, ok bool) {
	next, ok = r.keptEnd(seg)
	// The lane would append over a hole hiding a lost record, or one outranked, which a replay before the next checkpoint must find again.
	return next, ok && !slices.Contains(r.outrankedIn, seg) && !slices.ContainsFunc(r.holes, func(h hole) bool { return h.used && h.seg == seg })
}

// newestBefore is the newest LSN a record at a block of seg may have, by those found behind it: in its lane, or in the segment alone where its own
// header does not read.
func (r *Recovery) newestBefore(seg, block uint32) uint64 {
	hi := uint64(openHole)
	for _, t := range r.scanned {
		if t.seg == seg && t.end > block && t.seq == r.scannedSeq(seg) {
			hi = min(hi, t.lsn-1)
		}
	}
	for s := range r.lanes {
		for _, t := range r.lanes[s].tail {
			if r.segs[seg].state == segUsed && s == r.scanLane(int(seg)) && t.lsn != 0 && (t.seg == seg && t.end > block || r.segs[t.seg].seq > r.segs[seg].seq) {
				hi = min(hi, t.lsn-1)
			}
		}
	}
	return hi
}

// pastNewest reports a place behind the newest record the manifest lists for seg, as the read of that segment in full found it, or behind a mark in doubt
// newer than that one.
func (r *Recovery) pastNewest(seg, block uint32) bool {
	newest := r.segs[seg].newest
	return newest == 0 || slices.ContainsFunc(r.scanned, func(t scannedRecord) bool { return t.seg == seg && t.end <= block && t.lsn == newest }) ||
		slices.ContainsFunc(r.holes, func(h hole) bool { return h.mark && h.seg == seg && h.block < block && h.lo > newest })
}

// scannedSeq is the sequence of the last use of seg that the read of it in full found a record of.
func (r *Recovery) scannedSeq(seg uint32) (seq uint64) {
	for _, t := range r.scanned {
		if t.seg == seg {
			seq = max(seq, t.seq)
		}
	}
	return seq
}

// keptEnds is keptEnd, worked out once a segment.
func (r *Recovery) keptEnds() func(seg uint32) (next uint32, ok bool) {
	type end struct {
		next uint32
		ok   bool
	}
	ends := map[uint32]end{}
	return func(seg uint32) (uint32, bool) {
		e, seen := ends[seg]
		if !seen {
			e.next, e.ok = r.keptEnd(seg)
			ends[seg] = e
		}
		return e.next, e.ok
	}
}

// keptEnd is the block past the last record the log keeps in used segment seg, false when its newest was not found.
func (r *Recovery) keptEnd(seg uint32) (next uint32, ok bool) {
	if r.segs[seg].state != segUsed {
		return 0, false
	}
	next, newest := uint32(1), false
	for i := range r.lanes {
		for _, t := range r.lanes[i].tail {
			if t.seg == seg && (t.lsn <= r.durable || r.marking(t)) {
				next = max(next, t.end)
			}
			newest = newest || t.seg == seg && t.lsn == r.segs[seg].newest
		}
	}
	// The header of the segment's newest durable record does not check, behind the replay point, as
	// replay would have missed it: the blocks past the last one that does are live.
	return next, newest || r.segs[seg].newest == 0
}

// markSlots makes a slot segment of each segment the records replayed past the manifest's base
// write slots of, whatever its first block holds, which is chunk data that may even read as a
// segment header of this log. Only records of the segment's own newer than every slot write
// make it a log segment, opened again once its slots were freed; a segment opened again whose
// first round never became durable holds nothing, and its slots, freed, free it. A segment read
// in full because its first block did not decode may be sound: records found there lie in chunk
// data, or are a round in flight that opened it again, and are erased as any past the end, but for
// those under what a damaged header left (doubtReopened).
func (r *Recovery) markSlots() {
	for s := range r.segs {
		info := &r.segs[s]
		switch {
		case info.marks == 0, info.state == segQuarantined:
		case info.state == segUsed && info.newest > info.markNewest:
		case info.state == segSlot:
			info.slots, info.newest = info.slots|info.marks, max(info.newest, info.markNewest)
		default:
			info.state, info.slots, info.newest = segSlot, info.marks, info.markNewest
		}
	}
}

func (r *Recovery) deliver(d *DecodedRecord, seg, block uint32, out *Output) {
	ev := Event{
		Kind:         Replayed,
		LSN:          d.Record.LSN,
		Segment:      seg,
		Block:        block,
		LBA:          r.sb.LBA(seg, block),
		HeaderBlocks: d.Layout.HeaderBlocks,
	}
	out.emitRecord(ev, d)
	r.replayed += d.Layout.Blocks() * core.BlockSize
	ev = out.Events[len(out.Events)-1]
	for i := range ev.Entries {
		if e := &ev.Entries[i]; e.IsRaft() {
			lo, hi := spanOf(block, ev.HeaderBlocks, ev.Payloads[i], e.Length)
			r.raft.add(BlobRef{Segment: seg, Block: block, LSN: ev.LSN, Entry: uint16(i)}, lo, hi)
		}
	}
}

// count restores what group commit counted for a record as it retired: the replay and hold
// bytes after the manifest's replay floor, which a step checkpoint leaves behind its base, and
// its segment's newest LSN; and after its base, its segment's live blocks and the slots it writes.
func (r *Recovery) count(d *DecodedRecord, seg uint32) {
	if d.Record.LSN > r.replayFrom {
		r.replayBytes += d.Layout.Blocks() * core.BlockSize
		r.heldBytes += ordinaryBytes(d.Entries, nil, d.Layout)
		// The table lacks a record that failed its reads when its checkpoint ran.
		r.segs[seg].newest = max(r.segs[seg].newest, d.Record.LSN)
	}
	if d.Record.LSN > r.baseLSN {
		info := &r.segs[seg]
		info.live += d.Layout.DataBlocks + d.Layout.SlotBlocks
		for i := range d.Entries {
			if e := &d.Entries[i]; e.Kind == EntrySlot {
				s := &r.segs[e.Segment]
				s.marks |= 1 << e.Slot
				s.markNewest = d.Record.LSN
			}
		}
	}
}
