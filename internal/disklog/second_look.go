package disklog

import (
	"fmt"
	"math/bits"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// secondLook is the segments a start took for free with nothing read at block 1, each read once more before the log writes there or a checkpoint of
// this start passes it: a drive may have returned zeros for a record it returns well by then. Written over, or passed by a checkpoint, the
// record would be gone and no start could tell.
type secondLook struct {
	left []uint64 // the segments not read again yet
	from uint64   // the open sequence number of the first segment opened after the loaded manifest
	want uint32   // the segment a round, a slot or a checkpoint waits for, else 0
	seg  uint32   // the segment being read, else 0
	io   core.IOID
	buf  core.IOBuf
}

// lookBlocks is what a second look reads: the segment's header, the record behind it, and the one behind a start's empty one.
const lookBlocks = 3

// MisreadError reports a segment that a start took for free, as its first blocks read as nothing, and that holds a record of the log. The log stops
// with nothing written there. The next start reads the record, and says what is lost.
type MisreadError struct {
	Segment uint32
	LSN     uint64 // the record's, 0 where its header is longer than a block
}

// Error names the segment and the record.
func (e *MisreadError) Error() string {
	return fmt.Sprintf("segment %d, which read as free when this disk started, holds record %d of its log: that start opened without it, start the disk again", e.Segment, e.LSN)
}

func (l *Log) lookAgain(ctx *core.Context, from uint64, left []uint64) (err error) {
	l.look = secondLook{left: left, from: from}
	l.look.buf, err = ctx.Pool.Alloc(lookBlocks * core.BlockSize)
	return err
}

// next is the first segment not read again yet, else 0.
func (k *secondLook) next() uint32 {
	for w, set := range k.left {
		if set != 0 {
			return uint32(w*64 + bits.TrailingZeros64(set))
		}
	}
	return 0
}

// looking reports a second look asked for or under way.
func (l *Log) looking() bool { return l.look.want != 0 || l.look.seg != 0 }

// pumpLook reads the segment something waits for, one at a time.
func (l *Log) pumpLook(out *Output) {
	k := &l.look
	if k.want == 0 || k.seg != 0 || l.err != nil {
		return
	}
	want := k.want
	if k.want = 0; k.left[want/64]&(1<<(want%64)) == 0 {
		return // It was asked for again while its read was in flight.
	}
	k.seg, k.io = want, l.io()
	out.Actions = append(out.Actions, core.Action{Kind: core.ActDiskRead, IO: k.io, LBA: l.sb.LBA(k.seg, 0), Buf: k.buf, Len: lookBlocks * core.BlockSize})
}

// looked takes in a second look. A read that failed counts as one that found nothing: the start read the blocks as nothing, and a write there mends them.
func (l *Log) looked(ctx *core.Context, io core.IOID, derr core.DiskError, out *Output) bool {
	k := &l.look
	if k.seg == 0 || io != k.io {
		return false
	}
	seg := k.seg
	k.seg = 0
	if l.err != nil {
		return true
	}
	if derr == core.DiskOK {
		if lsn, ok := l.recordIn(seg, ctx.Pool.Bytes(k.buf)); ok {
			l.fail(ctx, &MisreadError{Segment: seg, LSN: lsn}, out)
			return true
		}
	}
	k.left[seg/64] &^= 1 << (seg % 64)
	l.advanceManifest(out)
	l.startRounds(ctx, out)
	return true
}

// recordIn reports a record at the start of segment seg, read into img, from after the loaded manifest, and its LSN. A start's empty record alone
// is none, as nothing is lost with it.
func (l *Log) recordIn(seg uint32, img []byte) (lsn uint64, ok bool) {
	for b := uint32(1); b < lookBlocks; b++ {
		p, ok := peekRecord(img[b*core.BlockSize:])
		if !ok || string(img[b*core.BlockSize:][:len(recordMagic)]) != recordMagic || p.logID != l.sb.LogID || p.offset != b || p.seq < l.look.from {
			return 0, false
		}
		if p.headerBlocks > 1 {
			return 0, true
		}
		h, err := DecodeHeader(img[b*core.BlockSize:], Place{LogID: l.sb.LogID, Seq: p.seq, Offset: b}, l.sb.SegmentBlocks-b, nil)
		if err != nil {
			return 0, false
		}
		if len(h.Entries) > 0 {
			return h.Record.LSN, true
		}
	}
	return 0, false
}
