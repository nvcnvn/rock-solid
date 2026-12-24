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
	if c, cerr := decodeSegmentSector(img[core.BlockSize-sectorSize : core.BlockSize]); cerr == nil && c.LogID == r.sb.LogID && c.Index == s {
		// The copy of a header whose first sector never landed over an older one, which is the one that reads.
		r.maxSeq = max(r.maxSeq, c.Seq)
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

// checkFirst leaves a record header longer than a block to the follow pass, which runs once
// NextSeq says whether it matters. The sequence even half a header names is never given out again, as a
// later round of that sequence could land the other half; nothing checks it, so one past any real
// sequence, which would wrap the next, is rot.
func (r *Recovery) checkFirst(ctx *core.Context, s uint32, img []byte, out *Output) {
	p, ok := r.candidate(img, 1, 0, true)
	if !ok {
		r.healsAt(img[:core.BlockSize], 1, 0, true)
		p, ok = r.candidate(img, 1, 0, true)
	}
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

// strayFirst reports a first block that is no segment header of this log before a record of it at
// block 1: the header is read a second time before the rounds behind it count as dropped.
func (r *Recovery) strayFirst(img []byte) bool {
	h, err := DecodeSegmentHeader(img)
	_, stray := r.candidate(img[core.BlockSize:], 1, 0, true)
	return stray && (err != nil || h.LogID != r.sb.LogID)
}

// healed reads the longest header block pos of seg can begin into window w and reports whether it set the one there right (heal), one
// that names the place, of any sequence with anySeq; ok is false while the read is on its way.
func (r *Recovery) healed(ctx *core.Context, w int, seg, pos uint32, seq uint64, anySeq bool, out *Output) (healed, ok bool) {
	img, ok := r.need(ctx, w, seg, pos, r.maxHeader, out)
	if !ok {
		return false, false
	}
	at, healed := r.healsAt(img, pos, seq, anySeq)
	if healed {
		r.healBlock(seg, pos, uint32(at/core.BlockSize), img)
	}
	return healed, true
}

// healing is a header block set right in memory, to be written back: its mark is the block, header the block its header starts at.
type healing struct {
	foundHeader
	header uint32
}

// healBlock has block b of the header at the start of img, sound now, written back to block pos of seg.
func (r *Recovery) healBlock(seg, pos, b uint32, img []byte) {
	if !slices.ContainsFunc(r.healing, func(w healing) bool { return w.segment == seg && w.block == pos+b }) {
		r.healing = append(r.healing, healing{foundHeader: foundHeader{segment: seg, block: pos + b, mark: slices.Clone(img[b*core.BlockSize:][:core.BlockSize])}, header: pos})
	}
}

// healPadding has the header h at block pos of seg written back whole, which checks though a sector of it is damaged: its parity, or
// ones past the end of a header that fits the first. Left so, one more damaged sector would cost the header.
func (r *Recovery) healPadding(seg, pos uint32, h []byte) {
	if r.cfg.Plants.HeaderRotUnseen {
		return
	}
	setParity(h)
	for b := range uint32(len(h) / core.BlockSize) {
		r.healBlock(seg, pos, b, h)
	}
}

func (r *Recovery) healsAt(img []byte, pos uint32, seq uint64, anySeq bool) (at int, ok bool) {
	if r.cfg.Plants.HeaderRotUnseen {
		return 0, false
	}
	return heal(img, func(h []byte) bool {
		_, named := r.candidate(h, pos, seq, anySeq)
		return named
	})
}

// healHeaders is the blocks of the headers set right, but for one recovery erases or marks. It writes them back: a read of a record's
// data takes its header's length from the first sector, and one more damaged sector would cost the header. It is none while the
// caller has yet to prove a slot segment, as a failed open writes nothing.
func (r *Recovery) healHeaders() (heals []foundHeader) {
	if len(r.unproven) > 0 {
		return nil
	}
	for _, w := range r.healing {
		if r.segs[w.segment].state == segUsed && !slices.ContainsFunc(r.erase, func(e foundHeader) bool {
			return e.segment == w.segment && (e.block == w.block || e.block == w.header && e.mark == nil)
		}) {
			heals = append(heals, w.foundHeader)
		}
	}
	return heals
}
