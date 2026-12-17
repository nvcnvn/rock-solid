package disklog

import "github.com/nvcnvn/rock-solid/internal/core"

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
	r.classify(s, img)
	r.nextHeader(ctx, slot, out)
}

func (r *Recovery) nextHeader(ctx *core.Context, slot int, out *Output) {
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
func (r *Recovery) classify(s uint32, img []byte) {
	h, err := DecodeSegmentHeader(img)
	info := &r.segs[s]
	switch {
	case err == nil && h.LogID == r.sb.LogID && h.Index == s:
		*info = segInfo{state: segUsed, lane: laneOf(h.Stream, h.Lane), seq: h.Seq}
		r.maxSeq = max(r.maxSeq, h.Seq)
		if h.Manifest.LSN > r.manifestPos.LSN {
			r.manifestPos = h.Manifest
		}
		r.checkFirst(s, img[core.BlockSize:])
	case isZero(img[:core.BlockSize]) || (err == nil && h.LogID != r.sb.LogID):
		*info = segInfo{state: segFree}
		r.checkFirst(s, img[core.BlockSize:])
	default:
		*info = segInfo{state: segSuspect, foreign: !r.cfg.NoSlots && !wasHeader(img, r.sb.LogID)}
		r.checkFirst(s, img[core.BlockSize:])
	}
}

// checkFirst leaves a record header longer than a block to the follow pass, which runs once
// NextSeq says whether it matters. The sequence even half a header names is never given out again, as a
// later round of that sequence could land the other half; nothing checks it, so one past any real
// sequence, which would wrap the next, is rot.
func (r *Recovery) checkFirst(s uint32, img []byte) {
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
	h, err := DecodeHeader(img, Place{LogID: r.sb.LogID, Seq: p.seq, Offset: 1}, r.sb.SegmentBlocks-1, r.scratch[:0])
	if err == nil {
		r.noteFirst(s, h)
	}
}

func (r *Recovery) noteFirst(s uint32, h RecordHeader) {
	r.segs[s].first = firstRecord{ok: true, doubt: h.Doubt, seq: h.Record.Seq, lsn: h.Record.LSN, durable: h.Record.Durable}
}

func (r *Recovery) noteFound(s, block uint32, seq, lsn, durable uint64) {
	r.found = append(r.found, foundHeader{segment: s, block: block, lsn: lsn, headerless: true})
	r.maxKnown = max(r.maxKnown, lsn)
	r.maxDurable = max(r.maxDurable, durable)
	r.maxSeq = max(r.maxSeq, seq)
}

// strayFirst reports a first block that is no segment header of this log before a record of it at
// block 1: the header is read a second time before the rounds behind it count as dropped.
func (r *Recovery) strayFirst(img []byte) bool {
	h, err := DecodeSegmentHeader(img)
	_, stray := r.candidate(img[core.BlockSize:], 1, 0, true)
	return stray && (err != nil || h.LogID != r.sb.LogID)
}
