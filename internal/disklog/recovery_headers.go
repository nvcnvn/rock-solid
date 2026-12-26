package disklog

import (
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
	info := &r.segs[s]
	switch {
	case err == nil && h.LogID == r.sb.LogID && h.Index == s:
		*info = segInfo{state: segUsed, lane: laneOf(h.Stream, h.Lane), seq: h.Seq}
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
		case info.state == segQuarantined, info.state == segUsed && info.seq >= next:
			continue
		case info.state == segUsed && info.listed && there && f.seq > info.seq && f.seq < next:
			info.state = segSuspect
		case stray && f.ok && !f.doubt && (info.state == segSlot || info.state == segUsed):
			r.noteFound(uint32(s), 1, f)
		}
		if info.state == segUsed && !info.listed {
			*info = segInfo{state: segFree, first: f}
		}
		if stray || info.state == segSuspect {
			r.scan = append(r.scan, uint32(s))
		}
	}
	return true
}

// checkFirst leaves a record header longer than a block to the follow pass, which runs once
// NextSeq says whether it matters. The sequence even half a header names is never given out again, as a
// later round of that sequence could land the other half; nothing checks it, so one past any real
// sequence, which would wrap the next, is rot.
func (r *Recovery) checkFirst(ctx *core.Context, s uint32, img []byte, out *Output) {
	p, ok := r.candidate(img, 1, 0, true)
	if !ok {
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
	f := firstRecord{ok: true, doubt: h.Doubt, seq: h.Record.Seq, lsn: h.Record.LSN, durable: h.Record.Durable}
	if mark {
		f.mark = h.markBlock(headerlessMagic)
	}
	return f
}

func (r *Recovery) noteFound(s, block uint32, f firstRecord) {
	r.found = append(r.found, foundHeader{segment: s, block: block, lsn: f.lsn, headerless: true, mark: f.mark})
	r.maxKnown = max(r.maxKnown, f.lsn)
	r.maxDurable = max(r.maxDurable, f.durable)
	r.maxSeq = max(r.maxSeq, f.seq)
}

// strayFirst reports a first block that is no segment header of this log before a record of it at
// block 1: the header is read a second time before the rounds behind it count as dropped.
func (r *Recovery) strayFirst(img []byte) bool {
	h, err := DecodeSegmentHeader(img)
	_, stray := r.candidate(img[core.BlockSize:], 1, 0, true)
	return stray && (err != nil || h.LogID != r.sb.LogID)
}
