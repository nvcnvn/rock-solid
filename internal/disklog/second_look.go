package disklog

import (
	"fmt"
	"math/bits"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// secondLook is the segments a start took for free with nothing read at block 1, each read once more before the log writes there or a checkpoint of
// this start passes it: a drive may have returned zeros for a record it returns well by then. Written over, or passed by a checkpoint, the
// record would be gone and no start could tell.
type secondLook struct {
	left    []uint64 // the segments not read again yet, those being read too, nil once none is
	from    uint64   // the open sequence number of the first segment opened after the loaded manifest
	want    bool     // whether a round or a slot found no segment that needs no look
	reads   [lookReads]lookRead
	told    []uint32 // the segments with the mark of a round the start tells its owner of, which nothing opens before the log is open
	closing bool     // whether the log's owner waits for the reads in flight alone to close it
}

type lookRead struct {
	seg uint32 // the segment being read, else 0
	io  core.IOID
	at  core.Tick // when the read was issued
	buf core.IOBuf
}

const (
	// lookBlocks is what a second look reads: the segment's header, the record behind it, and the one behind a start's empty one.
	lookBlocks = 3
	// lookReads is how many second looks are in flight at once at most (mostLooks).
	lookReads = 16
)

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

// startLooks has l look again at each free segment this start read nothing in, and keep the marks of dropped rounds that its owner is to hear of.
func (r *Recovery) startLooks(l *Log) {
	for _, m := range r.headerless {
		if m.lsn > r.filled {
			l.look.told = append(l.look.told, m.segment)
		}
	}
	l.look.from = r.nextSeq
	for s := range r.segs {
		if r.segs[s].blank && l.free[s/64]&(1<<(s%64)) != 0 {
			if l.look.left == nil {
				l.look.left = make([]uint64, len(l.free))
			}
			l.look.left[s/64] |= 1 << (s % 64)
		}
	}
}

func (k *secondLook) alloc(ctx *core.Context) (err error) {
	for i := range k.reads {
		if k.reads[i].buf, err = ctx.Pool.Alloc(lookBlocks * core.BlockSize); err != nil {
			return err
		}
	}
	return nil
}

func (k *secondLook) release(ctx *core.Context) {
	for i := range k.reads {
		if b := &k.reads[i].buf; *b != core.NoBuf {
			ctx.Pool.Free(*b)
			*b = core.NoBuf
		}
	}
}

// inFlight is how many segments are being read, and whether seg is one.
func (k *secondLook) inFlight(seg uint32) (n int, is bool) {
	for i := range k.reads {
		if s := k.reads[i].seg; s != 0 {
			n, is = n+1, is || s == seg
		}
	}
	return n, is
}

// close reports that no segment is being read, and otherwise has no further one read.
func (k *secondLook) close() bool {
	n, _ := k.inFlight(0)
	k.closing = n > 0
	return n == 0
}

// next is the segment to read next, the lowest, else 0.
func (k *secondLook) next() uint32 {
	for w, set := range k.left {
		for ; set != 0; set &= set - 1 {
			s := uint32(w*64 + bits.TrailingZeros64(set))
			if _, is := k.inFlight(s); !is {
				return s
			}
		}
	}
	return 0
}

// mostLooks is how many second looks may be in flight now: lookReads while a checkpoint waits for them or the log is idle, one beside rounds in flight,
// and before the log is open one if its first record or a slot found no segment without.
func (l *Log) mostLooks() int {
	switch k := &l.look; {
	case l.err != nil || k.closing:
		return 0
	case l.cp != nil && l.cp.ended || l.opened && l.count == 0:
		return lookReads
	case l.opened || k.want:
		return 1
	}
	return 0
}

// pumpLook reads the segments left from when the log is open, so that the first checkpoint, which waits for them all, finds them done.
func (l *Log) pumpLook(ctx *core.Context, out *Output) {
	k := &l.look
	if k.left == nil {
		return
	}
	n, _ := k.inFlight(0)
	for i := 0; n < l.mostLooks() && i < len(k.reads); i++ {
		r := &k.reads[i]
		if r.seg != 0 {
			continue
		}
		seg := k.next()
		if seg == 0 {
			return
		}
		n++
		r.seg, r.io, r.at = seg, l.io(), ctx.Now
		out.Actions = append(out.Actions, core.Action{Kind: core.ActDiskRead, IO: r.io, LBA: l.sb.LBA(seg, 0), Buf: r.buf, Len: lookBlocks * core.BlockSize})
	}
}

// looked takes in a second look. A read that failed counts as one that found nothing: the start read the blocks as nothing, and a write there mends them.
func (l *Log) looked(ctx *core.Context, io core.IOID, derr core.DiskError, out *Output) bool {
	k := &l.look
	i := slices.IndexFunc(k.reads[:], func(r lookRead) bool { return r.seg != 0 && r.io == io })
	if i < 0 {
		return false
	}
	seg := k.reads[i].seg
	k.reads[i].seg = 0
	if l.err != nil {
		return true
	}
	if derr == core.DiskOK {
		if lsn, ok := l.recordIn(seg, ctx.Pool.Bytes(k.reads[i].buf)); ok {
			l.fail(ctx, &MisreadError{Segment: seg, LSN: lsn}, out)
			return true
		}
	}
	if k.left[seg/64] &^= 1 << (seg % 64); !slices.ContainsFunc(k.left, func(set uint64) bool { return set != 0 }) {
		k.left = nil
	}
	l.advanceManifest(out)
	l.startRounds(ctx, out)
	return true
}

// recordIn reports a record at the start of segment seg, read into img, from after the loaded manifest, and its LSN. A start's empty record alone
// is none, as nothing is lost with it, but two are one: each idle start leaves another, and an acknowledged write may lie behind them all. A mark in
// doubt is one: the start did not say what is in doubt.
func (l *Log) recordIn(seg uint32, img []byte) (lsn uint64, ok bool) {
	for b := uint32(1); b < lookBlocks; b++ {
		p, ok := peekRecord(img[b*core.BlockSize:])
		if !ok || p.logID != l.sb.LogID || p.offset != b || p.seq < l.look.from {
			return 0, false
		}
		if p.headerBlocks > 1 {
			return 0, true
		}
		h, err := DecodeHeader(img[b*core.BlockSize:], Place{LogID: l.sb.LogID, Seq: p.seq, Offset: b}, l.sb.SegmentBlocks-b, nil)
		if err != nil {
			return 0, false
		}
		if len(h.Entries) > 0 || b == lookBlocks-1 {
			return h.Record.LSN, true
		}
	}
	return 0, false
}
