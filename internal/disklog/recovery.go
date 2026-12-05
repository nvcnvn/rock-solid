package disklog

import (
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// Mode says where recovery starts replaying.
type Mode uint8

// Recovery modes.
const (
	// ModeOpen loads the newest manifest and replays the records after its oldest replay LSN.
	ModeOpen Mode = iota + 1
	// ModeRebuild replays every record from the start of the log, taking from the manifest only its usage table and what is left to replay; it checks open on a log the cleaner never freed a segment of, and reports any other corrupt.
	ModeRebuild
)

var (
	// ErrNotFormatted reports a disk whose block 0 and superblock copy both read as zeros, as never written.
	ErrNotFormatted = errors.New("disk holds no superblock and was never written")
	// ErrUnrecognized reports a disk with no valid superblock whose block 0 or copy holds something, which only an operator may format.
	ErrUnrecognized = errors.New("disk holds no valid superblock but is not blank")
	// ErrCopyOnly matches any CopyOnlyError with errors.Is.
	ErrCopyOnly = errors.New("only the superblock copy is valid")
	// ErrCorrupt matches any CorruptError with errors.Is.
	ErrCorrupt = errors.New("log corrupt")
	// ErrRecovering reports a recovery call made at the wrong step.
	ErrRecovering = errors.New("recovery is not at that step")
)

// CopyOnlyError reports a block 0 of zeros or another format next to a valid copy, which only an operator may restore.
type CopyOnlyError struct {
	Block0 error
	Copy   Superblock
}

// Error names why block 0 failed and where the copy is.
func (e *CopyOnlyError) Error() string {
	return fmt.Sprintf("block 0 is not a superblock (%v) but the copy at LBA %d is valid", e.Block0, e.Copy.SuperblockCopyLBA())
}

// Is lets errors.Is match ErrCopyOnly.
func (e *CopyOnlyError) Is(target error) bool { return target == ErrCopyOnly }

// CorruptError reports a missing or damaged record that more records follow than rounds can be in flight, or that a durable manifest relies on.
type CorruptError struct {
	LSN uint64
}

// Error names the LSN.
func (e *CorruptError) Error() string { return fmt.Sprintf("log corrupt at LSN %d", e.LSN) }

// Is lets errors.Is match ErrCorrupt.
func (e *CorruptError) Is(target error) bool { return target == ErrCorrupt }

type recPhase uint8

const (
	recSuperblock recPhase = iota + 1
	recHeaders
	recFollow
	recQuarantine
	recManifest
	recLoad
	recReplay
	recErase
	recDone
	recFailed
	recSpent
)

type segState uint8

const (
	segFree segState = iota
	segUsed
	segSuspect
	segQuarantined
	segSlot
)

type segInfo struct {
	state  segState
	lane   int
	seq    uint64
	first  firstRecord
	listed bool
	live   uint32
	newest uint64
	// slots is a slot segment's slots in use; marks those the records replayed past the manifest's base name.
	slots      uint16
	marks      uint16
	markNewest uint64
}

// firstRecord is the record header of this log at block 1, of whatever segment sequence.
type firstRecord struct {
	ok      bool
	seq     uint64
	lsn     uint64
	durable uint64
}

type followSeg struct {
	segment uint32
	seq     uint64
}

type foundHeader struct {
	segment uint32
	block   uint32
	lsn     uint64
	repeat  bool
}

type window struct {
	buf   core.IOBuf
	cap   uint32
	seg   uint32
	start uint32
	n     uint32
	busy  bool
	valid bool
}

type tailRecord struct {
	seg uint32
	lsn uint64
	end uint32
}

type laneScan struct {
	segs      []uint32
	i         int
	pos       uint32
	searching bool
	lastLSN   uint64
	done      bool
	hasHead   bool
	head      DecodedRecord
	headSeg   uint32
	headBlock uint32
	headImg   []byte
	ents      []Entry
	tail      []tailRecord
}

// heldRecord is a record replay copied out of its lane's window to read past it: a record with
// slot writes that may be one of the rounds in flight, whose slot data it checks before
// delivering it, or one that follows such a record.
type heldRecord struct {
	d       DecodedRecord
	seg     uint32
	block   uint32
	merge   bool
	checked int
}

type ioKind uint8

const (
	ioBlock0 ioKind = iota + 1
	ioCopy
	ioRepair
	ioRepairSync
	ioHeader
	ioWindow
	ioErase
	ioEraseSync
)

type pendingIO struct {
	io   core.IOID
	kind ioKind
	slot int
}

type seekState uint8

const (
	seekPending seekState = iota
	seekFound
	seekEnd
)

// Recovery reads a disk's log back after a restart, finds where the durable log ends, and hands over to a Log that appends after it.
type Recovery struct {
	cfg        Config
	mode       Mode
	diskBlocks uint64
	nextIO     core.IOID
	phase      recPhase
	err        error
	pending    []pendingIO

	sb      Superblock
	b0      Superblock
	b0Err   error
	b0Blank bool
	copyLBA core.LBA

	maxHeader uint32
	hdrBufs   []core.IOBuf
	slotSeg   []uint32
	nextSeg   uint32
	hdrsDone  uint32
	win       []window
	scratch   []Entry

	segs   []segInfo
	pieces pieceSet
	raft   pieceSet
	follow []followSeg
	fi     int
	scan   []uint32
	qi     int
	qPos   uint32

	manifestPos ManifestPos
	manifest    Manifest
	hasManifest bool
	nextSeq     uint64
	chain       []chainEntry
	chainPieces [][]BlobRef
	mi, pi      int
	pieceStep   bool
	rest        []byte
	container   BlobRef
	bodies      [][]byte
	blobs       []BlobRef
	bi          int

	lanes       []laneScan
	minReplay   uint64
	expected    uint64
	gapped      bool
	maxKnown    uint64
	maxDurable  uint64
	maxSeq      uint64
	found       []foundHeader
	baseLSN     uint64
	replayFrom  uint64
	replayBytes uint64
	heldBytes   uint64
	replayed    uint64
	held        []heldRecord

	durable     uint64
	erase       []foundHeader
	eraseLeft   int
	resume      []cursor
	quarantined []uint32

	perStream  bool
	skipMerges bool
	stopEarly  bool
	pastGaps   bool
}

// Recover starts recovering the log on a disk of diskBlocks blocks, with IO IDs counting up from firstIO, taking its read buffers from the pool at once and a window for each lane past the hot and slot ones when Replay starts.
func Recover(ctx *core.Context, cfg Config, diskBlocks uint64, mode Mode, firstIO core.IOID, out *Output) (*Recovery, error) {
	maxRec := cfg.MaxRecordBytes / core.BlockSize
	if cfg.CommitDepth < 1 || cfg.ReadDepth < 1 || maxRec < 3 || (mode != ModeOpen && mode != ModeRebuild) || diskBlocks == 0 || !cfg.settled() {
		return nil, ErrBadConfig
	}
	r := &Recovery{cfg: cfg, mode: mode, diskBlocks: diskBlocks, nextIO: firstIO, phase: recSuperblock, nextSeq: 1}
	r.hdrBufs = make([]core.IOBuf, cfg.ReadDepth)
	r.slotSeg = make([]uint32, cfg.ReadDepth)
	r.win = make([]window, 2)
	winBlocks := uint32(min(maxRec, MaxSegmentBytes/core.BlockSize))
	r.maxHeader = winBlocks
	var err error
	for i := range r.hdrBufs {
		if r.hdrBufs[i], err = ctx.Pool.Alloc(2 * core.BlockSize); err != nil {
			break
		}
	}
	for i := range r.win {
		if err != nil {
			break
		}
		r.win[i].cap = winBlocks
		r.win[i].buf, err = ctx.Pool.Alloc(int(winBlocks) * core.BlockSize)
	}
	if err != nil {
		r.release(ctx)
		return nil, err
	}
	r.issue(ioBlock0, 0, core.Action{Kind: core.ActDiskRead, LBA: 0, Buf: r.hdrBufs[0], Len: core.BlockSize}, out)
	return r, nil
}

func (r *Recovery) release(ctx *core.Context) {
	for i, b := range r.hdrBufs {
		if b != core.NoBuf {
			ctx.Pool.Free(b)
			r.hdrBufs[i] = core.NoBuf
		}
	}
	for i := range r.win {
		if r.win[i].buf != core.NoBuf {
			ctx.Pool.Free(r.win[i].buf)
			r.win[i].buf = core.NoBuf
		}
	}
}

// Close returns recovery's buffers without resuming a log; it refuses while a read or write is in flight.
func (r *Recovery) Close(ctx *core.Context) error {
	if len(r.pending) > 0 {
		return ErrBusy
	}
	r.release(ctx)
	r.phase = recSpent
	return nil
}

// Err is the error recovery failed with, or nil.
func (r *Recovery) Err() error { return r.err }

// Superblock is the log's identity and geometry, once read.
func (r *Recovery) Superblock() Superblock { return r.sb }

// MaxBlobBytes is the largest blob one record of the resumed log holds, once the superblock is read.
func (r *Recovery) MaxBlobBytes() uint64 {
	if r.sb.SegmentBlocks < 3 || r.cfg.MaxRecordBytes < 3*core.BlockSize {
		return 0
	}
	return maxBlobBytes(itemRecordBlocks(r.cfg, r.sb))
}

// Manifest is the manifest recovery loaded, if any.
func (r *Recovery) Manifest() (Manifest, bool) { return r.manifest, r.hasManifest }

// ManifestPos is the position of the newest manifest a segment header names.
func (r *Recovery) ManifestPos() ManifestPos { return r.manifestPos }

// DurableLSN is the LSN of the newest durable record, once recovered.
func (r *Recovery) DurableLSN() uint64 { return r.durable }

// ReplayedBytes is the size of the records replay delivered.
func (r *Recovery) ReplayedBytes() uint64 { return r.replayed }

// Quarantined is the segments the manifest's table quarantines, or whose damaged header covers records before the replay point; group commit does not open them.
func (r *Recovery) Quarantined() []uint32 { return r.quarantined }

// Erased is the number of record headers past the durable end that recovery erased.
func (r *Recovery) Erased() int { return len(r.erase) }

func (r *Recovery) issue(kind ioKind, slot int, a core.Action, out *Output) {
	a.IO = r.nextIO
	r.nextIO++
	r.pending = append(r.pending, pendingIO{io: a.IO, kind: kind, slot: slot})
	out.Actions = append(out.Actions, a)
}

func (r *Recovery) fail(ctx *core.Context, err error, out *Output) {
	if r.phase == recFailed {
		return
	}
	r.phase, r.err = recFailed, err
	out.Events = append(out.Events, Event{Kind: RecoveryFailed, Err: err})
	if len(r.pending) == 0 {
		r.release(ctx)
	}
}

// OnEvent advances recovery on disk completions.
func (r *Recovery) OnEvent(ctx *core.Context, ev *core.Event, out *Output) {
	if ev.Kind != core.EvDiskDone {
		return
	}
	i := slices.IndexFunc(r.pending, func(p pendingIO) bool { return p.io == ev.IO })
	if i < 0 {
		return
	}
	p := r.pending[i]
	r.pending = slices.Delete(r.pending, i, i+1)
	if r.phase == recFailed || r.phase == recSpent {
		if r.phase == recFailed && len(r.pending) == 0 {
			r.release(ctx)
		}
		return
	}
	switch p.kind {
	case ioBlock0:
		r.onBlock0(ctx, ev.Err, out)
		return
	case ioCopy:
		r.onCopy(ctx, ev.Err, out)
		return
	}
	if ev.Err != core.DiskOK {
		r.fail(ctx, ev.Err, out)
		return
	}
	switch p.kind {
	case ioRepairSync:
		r.startHeaders(ctx, out)
	case ioHeader:
		r.onHeader(ctx, p.slot, out)
	case ioWindow:
		r.win[p.slot].busy = false
		r.win[p.slot].valid = true
		r.pump(ctx, out)
	case ioErase:
		if r.eraseLeft--; r.eraseLeft == 0 {
			r.issue(ioEraseSync, 0, core.Action{Kind: core.ActDiskFsync}, out)
		}
	case ioEraseSync:
		r.finish(out)
	}
}

func (r *Recovery) onBlock0(ctx *core.Context, derr core.DiskError, out *Output) {
	r.b0Err, r.b0Blank = nil, false
	if derr != core.DiskOK {
		r.b0Err = derr
	} else if sb, err := DecodeSuperblock(ctx.Pool.Bytes(r.hdrBufs[0])); err != nil {
		r.b0Err, r.b0Blank = err, isZero(ctx.Pool.Bytes(r.hdrBufs[0])[:core.BlockSize])
	} else if sb.DiskBlocks() > r.diskBlocks {
		r.b0Err = ErrMalformed
	} else {
		r.b0 = sb
	}
	if r.b0Err == nil {
		r.copyLBA = r.b0.SuperblockCopyLBA()
	} else {
		geo, err := GeometryFor(r.diskBlocks * core.BlockSize)
		if err != nil {
			r.failNoSuperblock(ctx, true, nil, out)
			return
		}
		r.copyLBA = geo.SuperblockCopyLBA()
	}
	r.issue(ioCopy, 0, core.Action{Kind: core.ActDiskRead, LBA: r.copyLBA, Buf: r.win[0].buf, Len: core.BlockSize}, out)
}

func (r *Recovery) failNoSuperblock(ctx *core.Context, copyBlank bool, copyErr error, out *Output) {
	var derr core.DiskError
	switch {
	case r.b0Blank && copyBlank:
		r.fail(ctx, ErrNotFormatted, out)
	case errors.As(r.b0Err, &derr) || errors.As(copyErr, &derr):
		r.fail(ctx, derr, out)
	default:
		r.fail(ctx, ErrUnrecognized, out)
	}
}

// onCopy applies the table of "Superblock repair" in docs/design/log-cleaning.md.
func (r *Recovery) onCopy(ctx *core.Context, derr core.DiskError, out *Output) {
	cp, cerr, blank := Superblock{}, error(derr), false
	if derr == core.DiskOK {
		blank = isZero(ctx.Pool.Bytes(r.win[0].buf)[:core.BlockSize])
		cp, cerr = DecodeSuperblock(ctx.Pool.Bytes(r.win[0].buf))
		if cerr == nil && (cp.SuperblockCopyLBA() != r.copyLBA || cp.DiskBlocks() > r.diskBlocks) {
			cerr = ErrMalformed
		}
	}
	var derr0 core.DiskError
	switch {
	case r.b0Err == nil:
		r.sb = r.b0
		if cerr != nil || cp != r.b0 {
			r.repair(ctx, r.copyLBA, out)
			return
		}
		r.startHeaders(ctx, out)
	case errors.As(r.b0Err, &derr0) || errors.Is(r.b0Err, ErrBadChecksum) || errors.Is(r.b0Err, ErrMalformed):
		if cerr != nil {
			r.failNoSuperblock(ctx, false, cerr, out)
			return
		}
		r.sb = cp
		r.repair(ctx, r.sb.SuperblockLBA(), out)
	case cerr == nil:
		r.fail(ctx, &CopyOnlyError{Block0: r.b0Err, Copy: cp}, out)
	default:
		r.failNoSuperblock(ctx, blank, cerr, out)
	}
}

func (r *Recovery) repair(ctx *core.Context, lba core.LBA, out *Output) {
	if _, err := AppendSuperblock(ctx.Pool.Bytes(r.hdrBufs[0])[:0], r.sb); err != nil {
		panic(fmt.Sprintf("disklog: a decoded superblock does not encode: %v", err))
	}
	r.issue(ioRepair, 0, core.Action{Kind: core.ActDiskWrite, LBA: lba, Buf: r.hdrBufs[0], Len: core.BlockSize}, out)
	r.issue(ioRepairSync, 0, core.Action{Kind: core.ActDiskFsync, Linked: true}, out)
}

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
	r.classify(r.slotSeg[slot], ctx.Pool.Bytes(r.hdrBufs[slot])[:2*core.BlockSize])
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
		*info = segInfo{state: segSuspect}
		r.checkFirst(s, img[core.BlockSize:])
	}
}

// checkFirst leaves a record header longer than a block to the follow pass, which runs once
// NextSeq says whether it matters.
func (r *Recovery) checkFirst(s uint32, img []byte) {
	p, ok := r.candidate(img, 1, 0, true)
	if !ok {
		return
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
	r.segs[s].first = firstRecord{ok: true, seq: h.Record.Seq, lsn: h.Record.LSN, durable: h.Record.Durable}
}

func (r *Recovery) noteFound(s, block uint32, seq, lsn, durable uint64) {
	r.found = append(r.found, foundHeader{segment: s, block: block, lsn: lsn})
	r.maxKnown = max(r.maxKnown, lsn)
	r.maxDurable = max(r.maxDurable, durable)
	r.maxSeq = max(r.maxSeq, seq)
}

// hasFirst reports whether a used segment's block 1 holds the record written with its header.
func (info *segInfo) hasFirst() bool { return info.first.ok && info.first.seq == info.seq }

type prelude struct {
	headerBlocks uint32
	logID        uint64
	seq          uint64
	offset       uint32
}

func peekRecord(b []byte) (prelude, bool) {
	if len(b) < preludeSize || string(b[:len(recordMagic)]) != recordMagic {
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

func (r *Recovery) need(ctx *core.Context, w int, seg, pos, n uint32, out *Output) ([]byte, bool) {
	win := &r.win[w]
	left := r.sb.SegmentBlocks - pos
	n = min(n, left)
	if win.valid && win.seg == seg && win.start <= pos && pos+n <= win.start+win.n {
		return ctx.Pool.Bytes(win.buf)[(pos-win.start)*core.BlockSize : win.n*core.BlockSize], true
	}
	if win.busy || r.phase == recFailed {
		return nil, false
	}
	if n > win.cap {
		ctx.Pool.Free(win.buf)
		var err error
		if win.buf, err = ctx.Pool.Alloc(int(n) * core.BlockSize); err != nil {
			win.buf, win.cap = core.NoBuf, 0
			r.fail(ctx, err, out)
			return nil, false
		}
		win.cap = n
	}
	count := max(n, min(win.cap, left))
	*win = window{buf: win.buf, cap: win.cap, seg: seg, start: pos, n: count, busy: true}
	r.issue(ioWindow, w, core.Action{Kind: core.ActDiskRead, LBA: r.sb.LBA(seg, pos), Buf: win.buf, Len: uint64(count) * core.BlockSize}, out)
	return nil, false
}

func (r *Recovery) seek(ctx *core.Context, w int, seg, pos uint32, seq uint64, anySeq bool, ents []Entry, out *Output) (uint32, RecordHeader, seekState) {
	for pos < r.sb.SegmentBlocks {
		img, ok := r.need(ctx, w, seg, pos, 1, out)
		if !ok {
			return pos, RecordHeader{}, seekPending
		}
		end := r.win[w].start + r.win[w].n
		for b := pos; b < end; b++ {
			blk := img[(b-pos)*core.BlockSize:]
			p, ok := r.candidate(blk, b, seq, anySeq)
			if !ok {
				continue
			}
			if b+min(p.headerBlocks, r.sb.SegmentBlocks-b) > end {
				r.need(ctx, w, seg, b, p.headerBlocks, out)
				return b, RecordHeader{}, seekPending
			}
			h, err := DecodeHeader(blk, Place{LogID: r.sb.LogID, Seq: p.seq, Offset: b}, r.sb.SegmentBlocks-b, ents[:0])
			if err == nil {
				return b, h, seekFound
			}
		}
		pos = end
	}
	return pos, RecordHeader{}, seekEnd
}

func (r *Recovery) pump(ctx *core.Context, out *Output) {
	switch r.phase {
	case recFollow:
		r.pumpFollow(ctx, out)
	case recQuarantine:
		r.pumpQuarantine(ctx, out)
	case recManifest:
		r.pumpManifest(ctx, out)
	case recLoad:
		r.pumpBlobs(ctx, out)
	case recReplay:
		r.pumpReplay(ctx, out)
	}
}

func (r *Recovery) startFollow(ctx *core.Context, out *Output) {
	r.phase = recFollow
	r.follow = slices.DeleteFunc(r.follow, func(f followSeg) bool { return f.seq < r.nextSeq && f.seq != r.segs[f.segment].seq })
	r.pumpFollow(ctx, out)
}

func (r *Recovery) pumpFollow(ctx *core.Context, out *Output) {
	for r.fi < len(r.follow) {
		s := r.follow[r.fi].segment
		img, ok := r.need(ctx, 0, s, 1, 1, out)
		if !ok {
			return
		}
		p, _ := peekRecord(img)
		if img, ok = r.need(ctx, 0, s, 1, p.headerBlocks, out); !ok {
			return
		}
		h, err := DecodeHeader(img, Place{LogID: r.sb.LogID, Seq: p.seq, Offset: 1}, r.sb.SegmentBlocks-1, r.scratch[:0])
		if err == nil {
			r.noteFirst(s, h)
		}
		r.fi++
	}
	r.startQuarantine(ctx, out)
}

// applyTable judges each segment by the loaded manifest, as "Recovery" in docs/design/on-disk-format.md says.
// A header of this log at NextSeq or more was opened after the base and is used, its row from
// replay; below it the table decides: listed, the row's state, left out, free under a stale
// header. A quarantined row stays quarantined without being read again, and a listed segment
// whose header reads as zeros or another log's is damaged, not free. A record at block 1 at
// NextSeq or more that its header does not match is a round in flight that opened the segment
// again: under a stale header the append rule makes it the only record that round wrote there,
// while a free-looking header may be damage, so that segment is read in full with the damaged
// ones. An older record at block 1 is left from an earlier use and ignored.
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
		stray := f.ok && f.seq >= next && f.seq != info.seq
		switch {
		case info.state == segSlot:
			// Block 1 is chunk data, unless a round in flight reopened the segment for records
			// after its last slot was freed.
			if f.ok && f.seq >= next {
				r.noteFound(uint32(s), 1, f.seq, f.lsn, f.durable)
			}
		case info.state == segUsed && info.seq < next:
			if stray {
				r.noteFound(uint32(s), 1, f.seq, f.lsn, f.durable)
			}
			if !info.listed {
				*info = segInfo{state: segFree}
			}
		case info.state == segFree && stray, info.state == segSuspect:
			r.scan = append(r.scan, uint32(s))
		}
	}
	return true
}

func (r *Recovery) startQuarantine(ctx *core.Context, out *Output) {
	if r.applyTable(ctx, out) {
		r.loaded(out)
	}
}

// startScan reads in full, once replay has delivered every record, the segments whose first
// block did not decode or whose block 1 holds a round in flight, except those replay found to be
// slot segments, whose first block is chunk data: a slot segment opened since the manifest would
// otherwise be read whole at every start. A slot segment whose block 1 holds a record of this log
// at NextSeq or more is read all the same: a round opened it again for records once its slots
// were freed, and if its header is damaged, durable records may follow.
func (r *Recovery) startScan(ctx *core.Context, out *Output) {
	r.markSlots()
	r.scan = slices.DeleteFunc(r.scan, func(s uint32) bool {
		info := &r.segs[s]
		return info.state == segSlot && !(info.first.ok && info.first.seq >= r.nextSeq)
	})
	r.phase, r.qPos = recQuarantine, 1
	r.pumpQuarantine(ctx, out)
}

// pumpQuarantine only collects what the segments read in full hold; whether a damaged one
// is free or quarantined depends on where replay finds the durable log ends.
func (r *Recovery) pumpQuarantine(ctx *core.Context, out *Output) {
	for r.qi < len(r.scan) {
		s := r.scan[r.qi]
		for r.qPos < r.sb.SegmentBlocks {
			b, h, st := r.seek(ctx, 0, s, r.qPos, 0, true, r.scratch, out)
			r.qPos = b
			if st == seekPending {
				return
			}
			if st == seekEnd {
				break
			}
			r.noteFound(s, b, h.Record.Seq, h.Record.LSN, h.Record.Durable)
			r.qPos = b + uint32(h.Layout.Blocks())
		}
		r.qi++
		r.qPos = 1
	}
	r.endReplay(ctx, out)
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
		return DecodedRecord{}, readBad
	}
	place := Place{LogID: r.sb.LogID, Seq: p.seq, Offset: block}
	if info := r.segs[seg]; info.state == segUsed {
		place.Seq = info.seq
	}
	left := r.sb.SegmentBlocks - block
	if img, ok = r.need(ctx, 0, seg, block, p.headerBlocks, out); !ok {
		return DecodedRecord{}, readPending
	}
	h, err := DecodeHeader(img, place, left, r.scratch[:0])
	if err != nil {
		return DecodedRecord{}, readBad
	}
	if img, ok = r.need(ctx, 0, seg, block, uint32(h.Layout.Blocks()), out); !ok {
		return DecodedRecord{}, readPending
	}
	d, err := DecodeRecord(img, place, left, r.scratch[:0])
	if err != nil {
		return DecodedRecord{}, readBad
	}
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

// pumpManifest reads the newest manifest a segment header names: its last piece, then the
// pieces of the snapshot and of every edit its list names, each manifest but the newest ending
// in its own last piece, whose bytes after its list are the end of its body.
func (r *Recovery) pumpManifest(ctx *core.Context, out *Output) {
	pos := r.manifestPos
	if pos.IsNone() {
		r.startFollow(ctx, out)
		return
	}
	corrupt := &CorruptError{LSN: pos.LSN}
	if !r.pieceStep {
		d, st := r.readRecord(ctx, pos.Segment, pos.Block, out)
		if st == readPending {
			return
		}
		i := slices.IndexFunc(d.Entries, func(e Entry) bool { return e.Kind == EntryBlob && e.BlobKind == BlobManifest })
		if st == readBad || d.Record.LSN != pos.LSN || i < 0 {
			r.fail(ctx, corrupt, out)
			return
		}
		pieces, rest, err := DecodeManifestPiece(d.Payload(i))
		if err != nil || slices.ContainsFunc(pieces[:len(pieces)-1], func(p []BlobRef) bool { return len(p) == 0 }) {
			r.fail(ctx, corrupt, out)
			return
		}
		r.chainPieces, r.rest, r.pieceStep = pieces, slices.Clone(rest), true
		r.container = BlobRef{Segment: pos.Segment, Block: pos.Block, LSN: pos.LSN, Entry: uint16(i)}
		r.keepPiece(r.container, &d)
		r.bodies, r.chain = make([][]byte, len(pieces)), make([]chainEntry, len(pieces))
		r.chain[len(pieces)-1].size = uint64(len(d.Payload(i)))
	}
	for ; r.mi < len(r.chainPieces); r.mi, r.pi = r.mi+1, 0 {
		list := r.chainPieces[r.mi]
		newest := r.mi == len(r.chainPieces)-1
		for r.pi < len(list) {
			b, kind, st := r.readBlob(ctx, list[r.pi], out)
			if st == readPending {
				return
			}
			ownLast := !newest && r.pi == len(list)-1
			if ownLast && st == readOK && kind == BlobManifest {
				r.chain[r.mi].size += uint64(len(b))
				_, rest, err := DecodeManifestPiece(b)
				if err != nil {
					st = readBad
				}
				b = rest
			} else if kind != BlobManifestPiece || ownLast {
				st = readBad
			} else {
				r.chain[r.mi].size += uint64(len(b))
			}
			if st == readBad {
				r.fail(ctx, corrupt, out)
				return
			}
			r.bodies[r.mi] = append(r.bodies[r.mi], b...)
			r.pi++
		}
		r.chain[r.mi].pieces = slices.Clone(list)
	}
	last := len(r.bodies) - 1
	r.bodies[last] = append(r.bodies[last], r.rest...)
	r.chain[last].pieces = append(r.chain[last].pieces, r.container)
	m, err := LoadManifest(r.bodies)
	if err != nil {
		r.fail(ctx, corrupt, out)
		return
	}
	r.manifest, r.hasManifest, r.nextSeq = m, true, m.NextSeq
	r.bodies, r.rest, r.chainPieces = nil, nil, nil
	r.startFollow(ctx, out)
}

func (r *Recovery) loaded(out *Output) {
	r.phase = recLoad
	out.Events = append(out.Events, Event{Kind: ManifestLoaded, Manifest: r.manifestPos})
}

// ReadBlob reads the blob at ref, such as a run piece the manifest names, between ManifestLoaded and Replay; a BlobRead event delivers it.
func (r *Recovery) ReadBlob(ctx *core.Context, ref BlobRef, out *Output) error {
	if r.phase != recLoad {
		return r.stepErr()
	}
	r.blobs = append(r.blobs, ref)
	r.pumpBlobs(ctx, out)
	return nil
}

func (r *Recovery) stepErr() error {
	if r.err != nil {
		return r.err
	}
	return ErrRecovering
}

func (r *Recovery) pumpBlobs(ctx *core.Context, out *Output) {
	for r.bi < len(r.blobs) {
		ref := r.blobs[r.bi]
		b, _, st := r.readBlob(ctx, ref, out)
		if st == readPending {
			return
		}
		if st == readBad {
			r.fail(ctx, &CorruptError{LSN: ref.LSN}, out)
			return
		}
		r.bi++
		out.emitBlob(ref, b)
	}
}

// Replay delivers the records after the manifest's oldest replay LSN, or all of them without one, as Replayed events in LSN order, then Recovered.
func (r *Recovery) Replay(ctx *core.Context, out *Output) error {
	if r.phase != recLoad {
		return r.stepErr()
	}
	if r.bi < len(r.blobs) {
		return ErrBusy
	}
	r.phase = recReplay
	if r.mode != ModeRebuild && r.hasManifest {
		r.minReplay = replayFloor(&r.manifest)
	}
	r.expected = r.minReplay + 1
	r.baseLSN, r.replayFrom = r.manifestPos.LSN, r.manifestPos.LSN
	if r.hasManifest {
		r.baseLSN, r.replayFrom = r.manifest.BaseLSN, replayFloor(&r.manifest)
	}
	lanes := laneMeta + 1
	for s := range r.segs {
		if r.segs[s].state == segUsed {
			lanes = max(lanes, r.scanLane(s)+1)
		}
	}
	r.lanes = make([]laneScan, lanes)
	for i := range r.lanes {
		r.lanes[i] = laneScan{segs: r.replaySegments(i), pos: 1}
		if len(r.lanes[i].segs) > 0 && !r.window(ctx, i, out) {
			return nil
		}
	}
	r.pumpReplay(ctx, out)
	return nil
}

// window gives lane i's scan a read window of its own, past the two recovery starts with.
func (r *Recovery) window(ctx *core.Context, i int, out *Output) bool {
	for len(r.win) <= i {
		r.win = append(r.win, window{})
	}
	if r.win[i].buf != core.NoBuf {
		return true
	}
	buf, err := ctx.Pool.Alloc(int(r.maxHeader) * core.BlockSize)
	if err != nil {
		r.fail(ctx, err, out)
		return false
	}
	r.win[i] = window{buf: buf, cap: r.maxHeader}
	return true
}

// replaySegments starts lane i at the last of its segments whose first record is at or before
// the first to replay: LSNs rise along a lane, but not along a stream, whose merge lanes keep
// filling segments opened before the shared lane's.
func (r *Recovery) replaySegments(i int) []uint32 {
	var segs []uint32
	for s := range r.segs {
		if r.segs[s].state == segUsed && r.scanLane(s) == i {
			segs = append(segs, uint32(s))
		}
	}
	slices.SortFunc(segs, func(a, b uint32) int {
		return cmp.Or(cmp.Compare(r.segs[a].seq, r.segs[b].seq), cmp.Compare(a, b))
	})
	start := 0
	for i, seg := range segs {
		if info := &r.segs[seg]; info.hasFirst() && info.first.lsn <= r.expected {
			start = i
		}
	}
	return segs[start:]
}

// scanLane is the lane replay reads used segment s in, or -1 for none, as the planted bugs
// of reading merge lanes per stream or not at all would.
func (r *Recovery) scanLane(s int) int {
	lane := r.segs[s].lane
	switch {
	case lane <= laneMeta:
	case r.perStream:
		return laneMeta
	case r.skipMerges:
		return -1
	}
	return lane
}

// pumpReplay merges the lanes by LSN. It stops delivering at the first missing LSN but scans
// every lane to its end, since the tail rule needs every record header past it. A merge lane's
// records count for the LSN chain and the tail rule but go to no index: a step's pieces count
// once a manifest names them. A record with slot writes within the last commit_depth LSNs found
// so far may be a round in flight whose slot write did not land, so replay holds it, and the
// records after it, until a header far enough past it is found, and checks its slot data as
// data in the log is checked once every lane has ended without one.
func (r *Recovery) pumpReplay(ctx *core.Context, out *Output) {
	for r.phase == recReplay {
		for i := range r.lanes {
			r.advance(ctx, i, out)
		}
		if r.phase != recReplay {
			return
		}
		var x *laneScan
		merge := false
		for i := range r.lanes {
			st := &r.lanes[i]
			if !st.hasHead && !st.done {
				return
			}
			if st.hasHead && (x == nil || st.head.Record.LSN < x.head.Record.LSN) {
				x, merge = st, i > laneMeta
			}
		}
		if len(r.held) > 0 {
			h := &r.held[0]
			torn := false
			if r.unsure(&h.d) {
				if x != nil {
					r.hold(x, merge)
					continue
				}
				st := r.checkSlots(ctx, h, out)
				if st == readPending {
					return
				}
				torn = st == readBad
			}
			r.take(ctx, &h.d, h.seg, h.block, h.merge, torn, out)
			r.held[0] = heldRecord{}
			r.held = r.held[1:]
			continue
		}
		if x == nil {
			r.startScan(ctx, out)
			return
		}
		if r.unsure(&x.head) {
			r.hold(x, merge)
			continue
		}
		r.take(ctx, &x.head, x.headSeg, x.headBlock, merge, false, out)
		x.hasHead = false
	}
}

// unsure reports a record next in the chain whose slot writes may not have landed: no header
// found so far names it durable or lies commit_depth or more LSNs past it, so its round may
// have been in flight. A slot freed after its record is held until a header names that record
// durable, so its data is never checked against a later write.
func (r *Recovery) unsure(d *DecodedRecord) bool {
	lsn := d.Record.LSN
	return !r.gapped && lsn == r.expected && d.Layout.SlotBlocks > 0 && lsn > r.maxDurable && lsn+uint64(r.cfg.CommitDepth) > r.maxKnown
}

// hold copies a lane's head out of the lane's window, so the lane reads on.
func (r *Recovery) hold(x *laneScan, merge bool) {
	img := slices.Clone(x.headImg)
	place := Place{LogID: r.sb.LogID, Seq: r.segs[x.headSeg].seq, Offset: x.headBlock}
	d, err := DecodeRecord(img, place, r.sb.SegmentBlocks-x.headBlock, nil)
	if err != nil {
		panic(fmt.Sprintf("disklog: a record that decoded in its window does not decode copied: %v", err))
	}
	r.held = append(r.held, heldRecord{d: d, seg: x.headSeg, block: x.headBlock, merge: merge})
	x.hasHead = false
}

// checkSlots reads each slot a held record writes and checks every block against its checksum.
func (r *Recovery) checkSlots(ctx *core.Context, h *heldRecord, out *Output) readState {
	w := len(r.lanes)
	if !r.window(ctx, w, out) {
		return readPending
	}
	for ; h.checked < len(h.d.Entries); h.checked++ {
		e := &h.d.Entries[h.checked]
		if e.Kind != EntrySlot {
			continue
		}
		img, ok := r.need(ctx, w, e.Segment, uint32(e.Slot)*core.BlocksPerChunk, core.BlocksPerChunk, out)
		if !ok {
			return readPending
		}
		for b := range uint16(core.BlocksPerChunk) {
			if core.CRC32C(img[int(b)*core.BlockSize:][:core.BlockSize]) != h.d.SlotCRC(h.checked, b) {
				return readBad
			}
		}
	}
	return readOK
}

// take puts the next record in LSN order into the chain, or past its end.
func (r *Recovery) take(ctx *core.Context, d *DecodedRecord, seg, block uint32, merge, torn bool, out *Output) {
	lsn := d.Record.LSN
	switch {
	case torn || r.gapped:
	case lsn == r.expected:
		r.count(d, seg)
		if !merge {
			r.deliver(d, seg, block, out)
		}
		r.expected++
		return
	case lsn < r.expected:
		r.fail(ctx, &CorruptError{LSN: lsn}, out)
		return
	case r.pastGaps:
		r.count(d, seg)
		if !merge {
			r.deliver(d, seg, block, out)
		}
		r.expected = lsn + 1
		return
	}
	r.gapped = true
	r.found = append(r.found, foundHeader{segment: seg, block: block, lsn: lsn})
}

// advance searches the rest of a segment after a block that holds no valid record, so damage
// cannot hide the records behind it.
func (r *Recovery) advance(ctx *core.Context, s int, out *Output) {
	st := &r.lanes[s]
	for !st.hasHead && !st.done && r.phase == recReplay {
		if st.i >= len(st.segs) {
			st.done = true
			return
		}
		seg := st.segs[st.i]
		seq := r.segs[seg].seq
		if st.pos >= r.sb.SegmentBlocks {
			st.i, st.pos, st.searching = st.i+1, 1, false
			continue
		}
		if st.searching {
			b, _, state := r.seek(ctx, s, seg, st.pos, seq, false, st.ents, out)
			st.pos = b
			if state == seekPending {
				return
			}
			st.searching = false
			continue
		}
		pos, left := st.pos, r.sb.SegmentBlocks-st.pos
		place := Place{LogID: r.sb.LogID, Seq: seq, Offset: pos}
		img, ok := r.need(ctx, s, seg, pos, 1, out)
		if !ok {
			return
		}
		p, ok := r.candidate(img, pos, seq, false)
		if !ok {
			st.searching, st.pos = true, pos+1
			continue
		}
		if img, ok = r.need(ctx, s, seg, pos, p.headerBlocks, out); !ok {
			return
		}
		h, err := DecodeHeader(img, place, left, st.ents[:0])
		if err != nil {
			st.searching, st.pos = true, pos+1
			continue
		}
		r.maxDurable = max(r.maxDurable, h.Record.Durable)
		n := uint32(h.Layout.Blocks())
		if img, ok = r.need(ctx, s, seg, pos, n, out); !ok {
			return
		}
		d, err := DecodeRecord(img, place, left, st.ents[:0])
		if err == nil && !r.slotsValid(&d, seg) {
			err = ErrMalformed
		}
		lsn := h.Record.LSN
		r.maxKnown = max(r.maxKnown, lsn)
		st.tail = append(st.tail, tailRecord{seg: seg, lsn: lsn, end: pos + n})
		st.pos = pos + n
		switch {
		case err != nil || lsn <= st.lastLSN:
			r.found = append(r.found, foundHeader{segment: seg, block: pos, lsn: lsn, repeat: err == nil})
		case lsn <= r.minReplay:
			st.lastLSN = lsn
		default:
			st.lastLSN = lsn
			st.head, st.headSeg, st.headBlock, st.hasHead, st.headImg = d, seg, pos, true, img[:n*core.BlockSize]
		}
	}
}

// slotsValid reports whether every slot a record writes is one the geometry has, outside the
// record's own segment.
func (r *Recovery) slotsValid(d *DecodedRecord, seg uint32) bool {
	for i := range d.Entries {
		if e := &d.Entries[i]; e.Kind == EntrySlot && (e.Segment >= r.sb.SegmentCount || e.Segment == seg || e.Slot >= r.sb.SlotsPerSegment()) {
			return false
		}
	}
	return true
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
// after its base, its segment's usage row and the slots it writes.
func (r *Recovery) count(d *DecodedRecord, seg uint32) {
	if d.Record.LSN > r.replayFrom {
		r.replayBytes += d.Layout.Blocks() * core.BlockSize
		r.heldBytes += ordinaryBytes(d.Entries, d.Layout)
	}
	if d.Record.LSN > r.baseLSN {
		info := &r.segs[seg]
		info.live += d.Layout.DataBlocks + d.Layout.SlotBlocks
		info.newest = d.Record.LSN
		for i := range d.Entries {
			if e := &d.Entries[i]; e.Kind == EntrySlot {
				s := &r.segs[e.Segment]
				s.marks |= 1 << e.Slot
				s.markNewest = d.Record.LSN
			}
		}
	}
}

// endReplay applies the rules of "Recovery" in docs/design/on-disk-format.md. A segment header fits in one
// sector, so a torn write leaves it whole or as it was, and a damaged one over records past
// the replay point is damage. The first missing LSN g ends the log only if no record header
// names g or later durable, every record header found past it lies within the commit_depth
// rounds that can be in flight, and no durable manifest lies past it; the manifest's LSN is past every LSN its usage table lists, so
// replay cannot miss a record of a segment the table lists without ending before it.
func (r *Recovery) endReplay(ctx *core.Context, out *Output) {
	var damaged, repeated uint64
	for _, f := range r.found {
		info := &r.segs[f.segment]
		if info.state != segSuspect && info.state != segQuarantined {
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
	case r.maxKnown >= g+uint64(r.cfg.CommitDepth) || r.maxDurable >= g || r.manifestPos.LSN >= g:
		r.fail(ctx, &CorruptError{LSN: g}, out)
		return
	}
	r.durable = g - 1
	if r.stopEarly && r.durable > 0 {
		r.durable--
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
		if info.state == segSuspect && info.listed {
			info.state = segQuarantined
		}
		switch info.state {
		case segSuspect:
			info.state = segFree
		case segQuarantined:
			r.quarantined = append(r.quarantined, uint32(s))
		}
	}
	r.resume = make([]cursor, len(r.lanes))
	for s := range r.lanes {
		st := &r.lanes[s]
		st.segs = slices.DeleteFunc(st.segs, func(seg uint32) bool { return r.segs[seg].state != segUsed })
		if len(st.segs) == 0 {
			continue
		}
		seg := st.segs[len(st.segs)-1]
		c := cursor{segment: seg, seq: r.segs[seg].seq, next: 1}
		for _, t := range st.tail {
			if t.seg == seg && t.lsn <= r.durable {
				c.next = max(c.next, t.end)
			}
		}
		r.resume[s] = c
	}
	for _, f := range r.found {
		if f.lsn > r.durable {
			if r.segs[f.segment].state == segSlot {
				panic(fmt.Sprintf("disklog: erasing a record at block %d of slot segment %d, whose slots are in use", f.block, f.segment))
			}
			r.erase = append(r.erase, f)
		}
	}
	r.phase = recErase
	if len(r.erase) == 0 {
		r.issue(ioEraseSync, 0, core.Action{Kind: core.ActDiskFsync}, out)
		return
	}
	zero := r.hdrBufs[0]
	clear(ctx.Pool.Bytes(zero))
	r.eraseLeft = len(r.erase)
	for _, f := range r.erase {
		r.issue(ioErase, 0, core.Action{Kind: core.ActDiskWrite, LBA: r.sb.LBA(f.segment, f.block), Buf: zero, Len: core.BlockSize}, out)
	}
}

// markSlots makes a slot segment of each segment the records replayed past the manifest's base
// write slots of, whatever its first block holds, which is chunk data that may even read as a
// segment header of this log. Only records of the segment's own newer than every slot write
// make it a log segment, opened again once its slots were freed; a segment opened again whose
// first round never became durable holds nothing, and its slots, freed, free it. A segment read
// in full because its first block did not decode is not damaged: records found there lie in chunk
// data, or are a round in flight that opened it again, and are erased as any past the end.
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

func (r *Recovery) finish(out *Output) {
	r.phase = recDone
	out.Events = append(out.Events, Event{Kind: Recovered, LSN: r.durable})
}

// Log returns recovery's buffers and resumes group commit after the durable log, each lane appending to its newest segment recovery keeps; a lane past the configured merge workers takes no more records.
func (r *Recovery) Log(ctx *core.Context) (*Log, error) {
	if r.phase != recDone {
		return nil, r.stepErr()
	}
	r.release(ctx)
	r.phase = recSpent
	l, err := newLog(ctx, r.cfg, r.sb, r.nextIO)
	if err != nil {
		return nil, err
	}
	l.phase = formatDone
	l.nextLSN, l.durableLSN = r.durable+1, r.durable
	l.nextSeq, l.recoveredSeq = max(r.maxSeq+1, r.nextSeq), r.nextSeq
	l.durableSeq = l.nextSeq
	l.manifest = r.manifestPos
	l.replayBytes = r.replayBytes
	l.heldBytes = r.heldBytes
	for i := range min(len(l.lanes), len(r.resume)) {
		l.lanes[i].asm = r.resume[i]
	}
	if r.hasManifest {
		l.chain, l.state = r.chain, r.manifest.Indexes
		l.live = []liveChain{{pos: r.manifestPos, entries: r.chain, replay: replayFloor(&r.manifest)}}
	}
	l.pieces, l.raft, l.namedLSN = r.pieces, r.raft, r.manifestPos.LSN
	for s := uint32(1); s < r.sb.SegmentCount; s++ {
		info := &r.segs[s]
		switch info.state {
		case segFree:
			l.free[s/64] |= 1 << (s % 64)
		case segUsed, segQuarantined:
			l.usage[s] = SegmentUsage{State: SegmentUsed, Live: info.live, Newest: info.newest}
			if r.cfg.Plants.RecoveryForgetsNewest {
				l.usage[s].Newest = 0
			}
			l.streams[s] = streamOfLane(info.lane)
			if info.state == segQuarantined {
				l.usage[s].State = SegmentQuarantined
			}
		case segSlot:
			l.usage[s] = SegmentUsage{State: SegmentSlot, Live: uint32(info.slots), Newest: info.newest}
			l.slots.setTaken(s, info.slots)
		}
	}
	if r.mode == ModeRebuild && r.hasManifest {
		l.pinnedLSN = r.manifestPos.LSN
	} else {
		l.recount(nil, false)
	}
	table := r.manifest.Segments
	for s := uint32(1); s < r.sb.SegmentCount; s++ {
		var was SegmentUsage
		if len(table) > 0 && table[0].Segment == s {
			was, table = table[0], table[1:]
			was.Segment = 0
		}
		if l.usage[s] != was {
			l.changed[s/64] |= 1 << (s % 64)
		}
	}
	l.checkSlots()
	l.relend()
	return l, nil
}
