package disklog

import (
	"bytes"
	"encoding/binary"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

func (r *Recovery) startHeaders(ctx *core.Context, out *Output) {
	if _, err := r.cfg.reserve(&r.sb); err != nil {
		r.fail(ctx, err, out)
		return
	}
	r.phase = recHeaders
	r.segs = make([]segInfo, r.sb.SegmentCount)
	r.pieces, r.raft = newPieceSet(r.sb.SegmentCount), newPieceSet(r.sb.SegmentCount)
	r.nextSeg = 1
	for slot := range r.hdrBufs {
		r.readHeader(slot, out)
	}
}

func (r *Recovery) readHeader(slot int, out *Output) {
	if r.nextSeg >= r.sb.SegmentCount {
		return
	}
	s := r.nextSeg
	r.nextSeg++
	r.slotSeg[slot] = s
	r.issue(ioHeader, slot, core.Action{Kind: core.ActDiskRead, LBA: r.sb.LBA(s, 0), Buf: r.hdrBufs[slot], Len: 2 * core.BlockSize}, out)
}

func (r *Recovery) onHeader(ctx *core.Context, slot int, out *Output) {
	s, img := r.slotSeg[slot], ctx.Pool.Bytes(r.hdrBufs[slot])[:2*core.BlockSize]
	if r.headAgain[slot] != s && r.strayFirst(img) {
		r.headAgain[slot] = s
		r.issue(ioHeader, slot, core.Action{Kind: core.ActDiskRead, LBA: r.sb.LBA(s, 0), Buf: r.hdrBufs[slot], Len: 2 * core.BlockSize}, out)
		return
	}
	r.classify(ctx, s, img, out)
	r.nextHeader(ctx, slot, out)
}

func (r *Recovery) nextHeader(ctx *core.Context, slot int, out *Output) {
	if r.phase == recFailed {
		return
	}
	r.readHeader(slot, out)
	if r.hdrsDone++; r.hdrsDone == r.sb.SegmentCount-1 {
		r.phase = recManifest
		r.pumpManifest(ctx, out)
	}
}

// classify reads block 1 along with the header: it holds the record written with the header,
// which locates a used segment for replay, or the record of a round in flight that opened the
// segment again and whose header never landed, which the loaded manifest's NextSeq tells from
// one left by an earlier use.
func (r *Recovery) classify(ctx *core.Context, s uint32, img []byte, out *Output) {
	h, err := DecodeSegmentHeader(img)
	if binary.LittleEndian.Uint64(img[sgLogID:]) == r.sb.LogID && r.later(ctx, err, s, 0, out) {
		return
	}
	if c, cerr := decodeSegmentSector(img[core.BlockSize-sectorSize : core.BlockSize]); cerr == nil && c.LogID == r.sb.LogID && c.Index == s {
		// The copy of a header whose first sector never landed over an older one, which is the one that reads.
		r.maxSeq = max(r.maxSeq, c.Seq)
	}
	info := &r.segs[s]
	if err == nil && h.LogID == r.sb.LogID && h.Index == s && !copied(img) {
		if b, err := AppendSegmentHeader(nil, h); err == nil {
			r.healBlock(s, 0, 0, 0, b)
		}
	}
	switch {
	case err == nil && h.LogID == r.sb.LogID && h.Index == s:
		*info = segInfo{state: segUsed, lane: laneOf(h.Stream, h.Lane), seq: h.Seq, names: h.Manifest.LSN}
		r.maxSeq = max(r.maxSeq, h.Seq)
		if h.Manifest.LSN > r.manifestPos.LSN {
			r.manifestPos = h.Manifest
		}
		r.checkFirst(ctx, s, img[core.BlockSize:], out)
	case isZero(img[:core.BlockSize]) || (err == nil && h.LogID != r.sb.LogID):
		*info = segInfo{state: segFree}
		r.checkFirst(ctx, s, img[core.BlockSize:], out)
	default:
		*info = segInfo{state: segSuspect, foreign: !r.cfg.NoSlots && !wasHeader(img, r.sb.LogID, s)}
		r.checkFirst(ctx, s, img[core.BlockSize:], out)
	}
}

// applyTable judges each segment by the loaded manifest, as docs/design/disk-recovery.md says.
// A header of this log at NextSeq or more was opened after the base and is used, its row from
// replay; below it the table decides: listed, the row's state, left out, free under a stale
// header. A quarantined row stays quarantined without being read again, and a listed segment
// whose header reads as zeros or another log's is damaged, not free. A record at block 1 at
// NextSeq or more that its header does not match opened the segment again, by a round in flight or
// under a header damaged since, which hides every round after it too: whatever the first block or
// the table says the segment is, it is read in full with the damaged ones, also behind one marked in
// doubt, which is no round itself. An older record at block 1 is left from an earlier use, unless it
// is newer than the header of a segment listed used: then the header is, and the segment is damaged.
func (r *Recovery) applyTable(ctx *core.Context, out *Output) bool {
	next := r.nextSeq
	for _, u := range r.manifest.Segments {
		if u.Segment >= r.sb.SegmentCount || u.State == SegmentSlot && (u.Live == 0 || u.Live >= 1<<r.sb.SlotsPerSegment()) {
			r.fail(ctx, &CorruptError{LSN: r.manifestPos.LSN}, out)
			return false
		}
		info := &r.segs[u.Segment]
		if u.State == SegmentSlot && info.state == segUsed && info.seq >= next {
			// Chunk data may read as a header of this log at NextSeq or more; markSlots decides.
			info.marks, info.markNewest = uint16(u.Live), u.Newest
			continue
		}
		if u.State != SegmentQuarantined && info.state == segUsed && info.seq >= next {
			continue
		}
		info.listed, info.live, info.newest = true, u.Live, u.Newest
		switch {
		case u.State == SegmentQuarantined:
			info.state = segQuarantined
		case u.State == SegmentSlot:
			info.state, info.live, info.slots = segSlot, 0, uint16(u.Live)
		case info.state == segFree:
			info.state = segSuspect
		}
	}
	for s := range r.segs {
		info := &r.segs[s]
		f := info.first
		there := f.ok || f.unread
		stray := there && f.seq >= next && f.seq != info.seq
		switch {
		case info.state == segQuarantined, info.state == segUsed && info.seq >= next && !(stray && f.seq > info.seq):
			continue
		case info.state == segUsed && info.listed && there && f.seq > info.seq && f.seq < next:
			info.state = segSuspect
		case stray && f.ok && !f.doubt && (info.state == segSlot || info.state == segUsed):
			r.noteFound(uint32(s), 1, f)
		}
		if info.state == segUsed && !info.listed {
			*info = segInfo{state: segFree, first: f, blank: info.blank}
		}
		if stray || info.state == segSuspect {
			r.scan = append(r.scan, uint32(s))
		}
	}
	return true
}

// noteAside notes the segments that record d, the next of the log, lists as quarantined where it ends a checkpoint newer than the loaded one. Only a
// header that this start did not read names that one, if any does. A start that reads it passes over what lies in such a segment, so this start
// opens none of them either, nor goes on in one.
func (r *Recovery) noteAside(d *DecodedRecord, seg, block uint32) {
	if d.Record.LSN <= r.manifestPos.LSN {
		return
	}
	for i, e := range d.Entries {
		if e.Kind != EntryBlob || e.BlobKind != BlobManifestPiece && e.BlobKind != BlobManifest {
			continue
		}
		if e.BlobKind == BlobManifestPiece {
			if r.newerPieces == nil {
				r.newerPieces = map[BlobRef][]byte{}
			}
			r.newerPieces[BlobRef{Segment: seg, Block: block, LSN: d.Record.LSN, Entry: uint16(i)}] = slices.Clone(d.Payload(i))
			continue
		}
		pieces, rest, err := DecodeManifestPiece(d.Payload(i))
		if err != nil {
			continue // A start that begins from it is refused.
		}
		var body []byte
		for _, ref := range pieces[len(pieces)-1] {
			body = append(body, r.newerPieces[ref]...)
		}
		r.newerPieces = nil
		body = append(body, rest...)
		var rows []SegmentUsage
		if m, err := DecodeManifest(body); err == nil {
			rows = m.Segments
		} else if edit, err := DecodeManifestEdit(body); err == nil {
			rows = edit.Segments
		}
		for _, u := range rows {
			if u.State == SegmentQuarantined && u.Segment < r.sb.SegmentCount {
				r.segs[u.Segment].aside = true
			}
		}
	}
}

// checkFirst leaves a record header longer than a block to the follow pass, which runs once
// NextSeq says whether it matters. The sequence even half a header names is never given out again, as a
// later round of that sequence could land the other half; nothing checks it, so one past any real
// sequence, which would wrap the next, is rot.
func (r *Recovery) checkFirst(ctx *core.Context, s uint32, img []byte, out *Output) {
	p, ok := r.candidate(img, 1, 0, true)
	if info := &r.segs[s]; !ok && info.state == segSuspect && !info.foreign {
		r.headBlank = append(r.headBlank, s)
	}
	if !ok {
		r.segs[s].blank = true
		return
	}
	if p.seq < 1<<63 {
		r.maxSeq = max(r.maxSeq, p.seq)
	}
	if p.headerBlocks > 1 {
		r.follow = append(r.follow, followSeg{segment: s, seq: p.seq})
		return
	}
	h, _, err := r.header(ctx, s, img, Place{LogID: r.sb.LogID, Seq: p.seq, Offset: 1}, r.scratch[:0], out)
	if err == nil {
		r.noteFirst(s, h)
	}
}

// noteFirst notes the record h at block 1 of segment s, or the LSN of one a recovery marked as
// dropped there under no header, which is no record any more.
func (r *Recovery) noteFirst(s uint32, h RecordHeader) {
	if h.headerless {
		r.noteHeaderless(s, h.Record)
		return
	}
	info := &r.segs[s]
	info.first = foundRecord(&h, info.state != segUsed || h.Record.Seq != info.seq)
}

// noteScanned notes the record h at block b of segment s, which a scan of a segment read in full found, or the
// LSN of one a recovery marked as dropped there under no header, or a mark in doubt, at any block. A mark at
// or below the replay floor is passed: a checkpoint since the restart that marked it holds its doubt.
func (r *Recovery) noteScanned(s, b uint32, h *RecordHeader) {
	switch {
	case h.headerless:
		r.noteHeaderless(s, h.Record)
	case h.Doubt && h.Record.LSN > r.replayFrom:
		r.noteMark(s, h)
	case h.Doubt:
	case !(b == 1 && slices.ContainsFunc(r.found, func(f foundHeader) bool { return f.segment == s && f.block == 1 })):
		r.noteFound(s, b, foundRecord(h, h.Record.LSN >= r.expected))
	}
}

// noteHeaderless notes a mark in segment s of a header a recovery dropped under no header of its segment. The header
// landed, so the LSN it names durable was: the mark keeps vouching for it, as for a record whose chunk block rotted.
func (r *Recovery) noteHeaderless(s uint32, rec Record) {
	r.headerless = append(r.headerless, headerlessMark{lsn: rec.LSN, segment: s, durable: rec.Durable})
	r.maxDurable = max(r.maxDurable, rec.Durable)
}

// foundRecord is what recovery keeps of header h, with its mark when h may have to be dropped under no
// header of its segment: a block of memory, which a start never takes for a segment under its own header.
func foundRecord(h *RecordHeader, mark bool) firstRecord {
	f := firstRecord{ok: true, doubt: h.Doubt, seq: h.Record.Seq, lsn: h.Record.LSN, durable: h.Record.Durable, knows: h.knows()}
	if mark {
		f.mark = h.marked(headerlessMagic)
	}
	return f
}

func (r *Recovery) noteFound(s, block uint32, f firstRecord) {
	r.found = append(r.found, foundHeader{segment: s, block: block, lsn: f.lsn, headerless: true, mark: f.mark})
	r.maxKnown = max(r.maxKnown, f.lsn)
	r.maxDurable = max(r.maxDurable, f.durable)
	r.maxSeq = max(r.maxSeq, f.seq)
}

// copied reports that the segment header block at the start of b holds its header twice.
func copied(b []byte) bool {
	return bytes.Equal(b[:sectorSize], b[core.BlockSize-sectorSize:core.BlockSize])
}

// strayFirst reports a first block that is no segment header of this log before a record of it at
// block 1, or one of this log's with a damaged sector: the header is read a second time before the rounds behind it count as dropped,
// or it is written back.
func (r *Recovery) strayFirst(img []byte) bool {
	h, err := DecodeSegmentHeader(img)
	_, stray := r.candidate(img[core.BlockSize:], 1, 0, true)
	ours := err == nil && h.LogID == r.sb.LogID
	return stray && !ours || ours && !copied(img)
}

// healed reads the longest header block pos of seg can begin into window w and reports whether it set the one there right (heal), one
// that names the place, of any sequence with anySeq; ok is false while the read is on its way.
func (r *Recovery) healed(ctx *core.Context, w int, seg, pos uint32, seq uint64, anySeq bool, out *Output) (healed, ok bool) {
	if img, ok := r.need(ctx, w, seg, pos, 1, out); !ok || isDead(img, placeOf(img)) {
		return false, ok // A dead header takes no read of the blocks behind it, as a start may meet thousands.
	}
	img, ok := r.need(ctx, w, seg, pos, r.maxHeader, out)
	if !ok {
		return false, false
	}
	was := [sectorSize]byte(img)
	at, healed := r.healsAt(img, pos, seq, anySeq)
	switch b := uint32(at / core.BlockSize); {
	case !healed:
	case at > 0 || anySeq || r.placeRot(append(was[:], img[sectorSize:core.BlockSize]...), Place{LogID: r.sb.LogID, Seq: seq, Offset: pos}, r.sb.SegmentBlocks-pos) != 0:
		head := pos
		if anySeq {
			head = 0
		}
		r.healBlock(seg, pos, b, head, img)
	case r.rebuiltAt(seg, pos) == nil:
		r.rebuilt = append(r.rebuilt, foundHeader{segment: seg, block: pos, head: pos, mark: slices.Clone(img[:core.BlockSize])})
	}
	return healed, true
}

// rebuiltAt is the header at block pos of seg whose first sector was rebuilt over one that does not read as this header's rotted: that
// sector was replaced after the header landed, or it never landed, and then an earlier start may have dropped the round without seeing
// it. Its record replays only as one with a bad chunk block does, once a later header vouches for it, and never beside another of
// its LSN; else its writes go in doubt and the header is marked. It is nil for any other.
func (r *Recovery) rebuiltAt(seg, pos uint32) *foundHeader {
	i := slices.IndexFunc(r.rebuilt, func(f foundHeader) bool { return f.segment == seg && f.block == pos })
	if i < 0 {
		return nil
	}
	return &r.rebuilt[i]
}

// keepRebuilt has the header at a block of seg, of a record the log keeps or a mark, written back if its first sector was rebuilt.
func (r *Recovery) keepRebuilt(seg, block uint32) {
	if w := r.rebuiltAt(seg, block); w != nil {
		r.healing = append(r.healing, *w)
	}
}

// unjudge forgets that a lane's scan set right the header at block pos of seg, which it reads again: what is written back is
// what the last read shows, as a header found lost then has its block written over instead.
func (r *Recovery) unjudge(seg, pos uint32) {
	at := func(f foundHeader) bool { return f.segment == seg && f.head == pos }
	r.rebuilt, r.healing = slices.DeleteFunc(r.rebuilt, at), slices.DeleteFunc(r.healing, at)
}

// disown takes a record for one from before a start, or one with a rebuilt first sector, whose LSN the log gave out again, for what lay there before it was rebuilt.
func (r *Recovery) disown(d *DecodedRecord, seg, block uint32) {
	end := block + uint32(d.Layout.Blocks())
	for i := range r.lanes {
		r.lanes[i].tail = slices.DeleteFunc(r.lanes[i].tail, func(t tailRecord) bool { return t.seg == seg && t.end == end })
	}
	if d.knows() < r.known { // else it says what another start's own record does, and the log may go on behind it
		r.segs[seg].outranked = block
	}
	if !r.loseOutranked(d, seg) {
		r.halves = append(r.halves, foundHeader{segment: seg, block: block})
	}
}

// healBlock has block b of the header at the start of img, sound now, written back to block pos of seg; head is pos when a lane's scan judged it.
func (r *Recovery) healBlock(seg, pos, b, head uint32, img []byte) {
	if !slices.ContainsFunc(r.healing, func(f foundHeader) bool { return f.segment == seg && f.block == pos+b }) {
		r.healing = append(r.healing, foundHeader{segment: seg, block: pos + b, head: head, mark: slices.Clone(img[b*core.BlockSize:][:core.BlockSize])})
	}
}

// healPadding has the header h at block pos of seg written back whole, which checks though a sector of it is damaged: its parity, or
// ones past the end of a header that fits the first. Left so, one more damaged sector would cost the header.
func (r *Recovery) healPadding(seg, pos uint32, h []byte) {
	if r.cfg.Plants.HeaderRotUnseen {
		return
	}
	setParity(h, len(h)-sectorSize)
	for b := range uint32(len(h) / core.BlockSize) {
		r.healBlock(seg, pos, b, pos, h)
	}
}

func (r *Recovery) healsAt(img []byte, pos uint32, seq uint64, anySeq bool) (at int, ok bool) {
	if r.cfg.Plants.HeaderRotUnseen {
		return 0, false
	}
	return heal(img, func(h []byte) bool {
		_, named := r.candidate(h, pos, seq, anySeq)
		return named
	}, false)
}

// rebuilds reports that the block at the start of b holds a header of block pos of a segment of seq but for its first sector.
func (r *Recovery) rebuilds(b []byte, pos uint32, seq uint64) bool {
	if !rebuildsMagic(b) {
		return false
	}
	_, ok := r.healsAt(slices.Clone(b[:core.BlockSize]), pos, seq, false)
	return ok
}

// healHeaders is the blocks of the headers set right, but for one recovery erases or writes a dead header over. It writes them back: a read of a
// record's data takes its header's length from the first sector, and one more damaged sector would cost the header.
func (r *Recovery) healHeaders() []foundHeader {
	return slices.DeleteFunc(r.healing, func(f foundHeader) bool {
		over := func(e foundHeader) bool { return e.segment == f.segment && e.block == f.block }
		erased := func(e foundHeader) bool { return over(e) && e.mark == nil }
		return r.segs[f.segment].state != segUsed || slices.ContainsFunc(r.erase, erased) || slices.ContainsFunc(r.dead, over)
	})
}
