package disklog

import (
	"encoding/binary"

	"github.com/nvcnvn/rock-solid/internal/core"
)

type prelude struct {
	headerBlocks uint32
	logID        uint64
	seq          uint64
	offset       uint32
}

func peekRecord(b []byte) (prelude, bool) {
	if len(b) < preludeSize || !isRecordMagic(string(b[:len(recordMagic)])) {
		return prelude{}, false
	}
	return prelude{
		headerBlocks: uint32(binary.LittleEndian.Uint16(b[recHeaderBlocks:])),
		logID:        binary.LittleEndian.Uint64(b[recLogID:]),
		seq:          binary.LittleEndian.Uint64(b[recSeq:]),
		offset:       binary.LittleEndian.Uint32(b[recOffset:]),
	}, true
}

func (r *Recovery) candidate(b []byte, block uint32, seq uint64, anySeq bool) (prelude, bool) {
	p, ok := peekRecord(b)
	ok = ok && p.logID == r.sb.LogID && p.offset == block && p.headerBlocks > 0 && p.headerBlocks <= r.maxHeader && (anySeq || p.seq == seq)
	return p, ok
}

type readState uint8

const (
	readPending readState = iota
	readOK
	readBad
)

// readRecord trusts the record's own segment sequence only outside used segments, where the
// segment header that would give it is damaged.
func (r *Recovery) readRecord(ctx *core.Context, seg, block uint32, out *Output) (DecodedRecord, readState) {
	if seg == 0 || seg >= r.sb.SegmentCount || block == 0 || block >= r.sb.SegmentBlocks {
		return DecodedRecord{}, readBad
	}
	img, ok := r.need(ctx, 0, seg, block, 1, out)
	if !ok {
		return DecodedRecord{}, readPending
	}
	p, ok := r.candidate(img, block, 0, true)
	if !ok {
		healed, ok := r.healed(ctx, 0, seg, block, 0, true, out)
		if !ok {
			return DecodedRecord{}, readPending
		}
		if !healed {
			r.asked = 1
			return DecodedRecord{}, readBad
		}
		return r.readRecord(ctx, seg, block, out)
	}
	place := Place{LogID: r.sb.LogID, Seq: p.seq, Offset: block}
	if info := r.segs[seg]; info.state == segUsed {
		place.Seq = info.seq
	}
	left := r.sb.SegmentBlocks - block
	if img, ok = r.need(ctx, 0, seg, block, p.headerBlocks, out); !ok {
		return DecodedRecord{}, readPending
	}
	h, _, err := r.header(ctx, seg, img, place, r.scratch[:0], out)
	if err != nil {
		return DecodedRecord{}, readBad
	}
	if img, ok = r.need(ctx, 0, seg, block, uint32(h.Layout.Blocks()), out); !ok {
		return DecodedRecord{}, readPending
	}
	d, err := decodeRotten(img, place, left, r.scratch[:0])
	if err != nil {
		return DecodedRecord{}, readBad
	}
	r.asideOld = true
	return d, readOK
}

func (r *Recovery) readBlob(ctx *core.Context, ref BlobRef, out *Output) ([]byte, BlobKind, readState) {
	d, st := r.readRecord(ctx, ref.Segment, ref.Block, out)
	if st != readOK {
		return nil, 0, st
	}
	if d.Record.LSN != ref.LSN || int(ref.Entry) >= len(d.Entries) || d.Entries[ref.Entry].Kind != EntryBlob {
		return nil, 0, readBad
	}
	r.keepPiece(ref, &d)
	return d.Payload(int(ref.Entry)), d.Entries[ref.Entry].BlobKind, readOK
}

// keepPiece counts a blob recovery read as live: a piece of the loaded manifest, or one its
// owner read for the runs that manifest names.
func (r *Recovery) keepPiece(ref BlobRef, d *DecodedRecord) {
	e := &d.Entries[ref.Entry]
	lo, hi := spanOf(ref.Block, d.Layout.HeaderBlocks, PayloadOffset(d.Entries, int(ref.Entry)), e.Length)
	r.pieces.add(ref, lo, hi)
}
