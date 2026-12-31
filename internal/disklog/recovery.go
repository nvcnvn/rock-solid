package disklog

import (
	"cmp"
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
	// ErrCorrupt matches any CorruptError with errors.Is.
	ErrCorrupt = errors.New("log corrupt")
	// ErrRecovering reports a recovery call made at the wrong step.
	ErrRecovering = errors.New("recovery is not at that step")
)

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
	recLost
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
	state           segState
	lane            int
	seq             uint64
	names           uint64 // the LSN of the manifest its header names
	first           firstRecord
	listed, foreign bool
	// aside is set for a segment that a checkpoint newer than the loaded one, by a record replayed, lists as quarantined.
	aside bool
	// blank is set where block 1 read as no record header.
	blank  bool
	live   uint32
	newest uint64
	// slots is a slot segment's slots in use; marks those the records replayed past the manifest's base name.
	slots      uint16
	marks      uint16
	markNewest uint64
	// outranked is the block of the last record found here so far to be from before a start, 0 for none.
	outranked uint32
	// gap is set where the replay point passed a record that no other ends in front of: a start may have missed it, and no lane goes on behind it.
	gap bool
}

// firstRecord is the record header of this log at block 1, of whatever segment sequence.
type firstRecord struct {
	ok, doubt bool
	// unread is set, and ok not, for one of sequence seq a later block of whose header failed its read.
	unread            bool
	seq, lsn, durable uint64
	knows             uint64
	mark              []byte
}

type followSeg struct {
	segment uint32
	seq     uint64
}

type window struct {
	buf   core.IOBuf
	cap   uint32
	seg   uint32
	start uint32
	n     uint32
	busy  bool
	valid bool
	// next is the block a window read again a block at a time reads next, and at when the window's read went out.
	next uint32
	at   core.Tick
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
	ioMarkSync
	ioEraseSync
	ioBlock
	ioHeaderOnly
	ioSecond
	ioFlush
	ioStart
)

type pendingIO struct {
	io   core.IOID
	kind ioKind
	slot int
	lba  core.LBA
}

// Recovery reads a disk's log back after a restart, finds where the durable log ends, and hands over to a Log that appends after it.
type Recovery struct {
	cfg        Config
	mode       Mode
	diskBlocks uint64
	nextIO     core.IOID
	phase      recPhase
	err        error
	pending    []pendingIO

	sb, b0  Superblock
	wrote   core.LBA // where the last mark, dead header or erasure went
	b0Err   error
	b0Blank bool
	copyLBA core.LBA
	search  copyScan

	maxHeader uint32
	hdrBufs   []core.IOBuf
	slotSeg   []uint32
	headAgain []uint32
	headAlone [][]byte // block 0 read alone, until block 1 is
	nextSeg   uint32
	hdrsDone  uint32
	win       []window
	one       []core.IOBuf
	markQueue []foundHeader
	marksLeft [][]foundHeader // each for after the flush of the ones before it
	deadEnds  []foundHeader
	// healing is the header blocks to write back, rebuilt those whose first sector nothing shows landed.
	healing, rebuilt []foundHeader
	scratch          []Entry

	segs   []segInfo
	pieces pieceSet
	raft   pieceSet
	follow []followSeg
	fi     int
	scan   []uint32
	early  int
	qi     int
	qPos   uint32

	manifestPos ManifestPos
	manifest    Manifest
	hasManifest bool
	nextSeq     uint64
	chain       []chainEntry
	chainPieces [][]BlobRef
	mi, pi, bi  int
	pieceStep   bool
	rest        []byte
	container   BlobRef
	bodies      [][]byte
	blobs       []BlobRef

	lanes       []laneScan
	minReplay   uint64
	expected    uint64
	gapped      bool
	lost        []LostRecord
	outranked   []LostRecord
	outrankedIn []uint32 // the segment of each of outranked
	holes       []hole
	doubted     []Entry
	marks       []uint64
	marked      []Entry
	taken       []TakenDecision
	markSegs    []uint32
	maxKnown    uint64
	maxDurable  uint64
	markDurable uint64
	keptDurable uint64
	keptRot     uint64
	slotted     []keptSlots
	maxSeq      uint64
	filled      uint64 // the newest LSN replay took that is not a start's first record
	known       uint64 // the newest LSN the records taken so far prove durable (DecodedRecord.knows)
	found       []foundHeader
	halves      []foundHeader
	asks        []foundHeader // beside a lost record, where only the owner's index says whether a live one lies
	aside       []core.LBA    // the blocks of window 0 that failed their reads before replay
	asideOld    bool          // what window 0 was read for is read
	asked       uint32        // how many blocks need was last asked for
	headerless  []headerlessMark
	newerPieces map[BlobRef][]byte // the pieces replayed of a checkpoint newer than the loaded one
	baseLSN     uint64
	replayFrom  uint64
	replayBytes uint64
	heldBytes   uint64
	replayed    uint64
	held        []heldRecord
	unread      []core.LBA
	scanBad     []core.LBA // the blocks a read of a segment in full found bad
	scanSeq     uint64     // the sequence of the records that lie end to end from block 1 of the segment read in full
	scanEnd     uint32     // where the last of them ends, 0 for none
	scanEnds    []core.LBA
	scanned     []scannedRecord
	blanks      []core.LBA
	slotHeads   []core.LBA
	headless    []uint32
	headBlank   []uint32 // the segments whose own header does not read and whose block 1 read as no record
	unproven    []uint32
	slotsLeft   []uint32
	unreadErr   error
	// rereadEnd is when the start stops reading failed blocks again (rereadFor), 0 before the first.
	rereadEnd core.Tick

	durable     uint64
	erase, dead []foundHeader
	gone        []LostAt // dead headers found
	landed      map[uint64]landing
	eraseLeft   int
	resume      []cursor
	quarantined []uint32

	perStream              bool
	skipMerges             bool
	stopEarly, pastGaps    bool
	trustTorn, deafToMarks bool
	oneWord, erasesAtOnce  bool
	passUnread, forgetKept bool
	resumesBehind          bool
	trustsBehind           bool
}

// Recover starts recovering the log on a disk of diskBlocks blocks, with IO IDs counting up from firstIO, taking its read buffers from the pool at once and a window for each lane past the hot and slot ones when Replay starts. It flushes the device before it reads: a write that failed before a restart or a rebuild may sit in the drive's cache, which reads see until a flush decides whether it lands, so recovery reads only what the drive decided.
func Recover(ctx *core.Context, cfg Config, diskBlocks uint64, mode Mode, firstIO core.IOID, out *Output) (*Recovery, error) {
	maxRec := cfg.MaxRecordBytes / core.BlockSize
	if cfg.CommitDepth < 1 || cfg.ReadDepth < 1 || maxRec < 3 || (mode != ModeOpen && mode != ModeRebuild) || diskBlocks == 0 || !cfg.settled() {
		return nil, ErrBadConfig
	}
	r := &Recovery{cfg: cfg, mode: mode, diskBlocks: diskBlocks, nextIO: firstIO, phase: recSuperblock, nextSeq: 1}
	r.hdrBufs = make([]core.IOBuf, cfg.ReadDepth)
	r.slotSeg, r.headAgain, r.headAlone = make([]uint32, cfg.ReadDepth), make([]uint32, cfg.ReadDepth), make([][]byte, cfg.ReadDepth)
	r.maxHeader = uint32(min(maxRec, MaxSegmentBytes/core.BlockSize))
	err := poolFits(ctx.Pool, RecoveryBytes(cfg))
	for i := 0; err == nil && i < len(r.hdrBufs); i++ {
		r.hdrBufs[i], err = ctx.Pool.Alloc(2 * core.BlockSize)
	}
	for i := 0; err == nil && i < 2; i++ {
		err = r.takeWindow(ctx, i, r.maxHeader)
	}
	if err != nil {
		r.release(ctx)
		return nil, err
	}
	r.issue(ioFlush, 0, core.Action{Kind: core.ActDiskFsync, Settle: true}, out)
	return r, nil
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

func (r *Recovery) issue(kind ioKind, slot int, a core.Action, out *Output) {
	a.IO = r.nextIO
	r.nextIO++
	r.pending = append(r.pending, pendingIO{io: a.IO, kind: kind, slot: slot, lba: a.LBA})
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

// OnEvent advances recovery on disk completions and on TrimTimer.
func (r *Recovery) OnEvent(ctx *core.Context, ev *core.Event, out *Output) {
	if ev.Kind == core.EvTimer && ev.Timer == TrimTimer {
		r.onTimer(ctx, out)
	}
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
	case ioFlush:
		r.onFlush(ctx, ev.Err, out)
		return
	case ioBlock0:
		r.onBlock0(ctx, ev.Err, out)
		return
	case ioCopy:
		r.onCopy(ctx, ev.Err, out)
		return
	case ioBlock:
		r.onBlock(ctx, p.slot, ev.Err, out)
		return
	case ioHeader:
		if ev.Err != core.DiskOK {
			r.issue(ioHeaderOnly, p.slot, core.Action{Kind: core.ActDiskRead, LBA: r.sb.LBA(r.slotSeg[p.slot], 0), Buf: r.hdrBufs[p.slot], Len: core.BlockSize}, out)
			return
		}
	case ioHeaderOnly:
		if ev.Err == core.DiskOK {
			r.headAlone[p.slot] = slices.Clone(ctx.Pool.Bytes(r.hdrBufs[p.slot])[:core.BlockSize])
		}
		r.issue(ioSecond, p.slot, core.Action{Kind: core.ActDiskRead, LBA: r.sb.LBA(r.slotSeg[p.slot], 1), Buf: r.hdrBufs[p.slot], Len: core.BlockSize}, out)
		return
	case ioSecond:
		if r.headAlone[p.slot] != nil {
			r.headerOnly(ctx, p.slot, ev.Err, out)
			return
		}
		r.headerUnread(ctx, p.slot, ev.Err, out)
		return
	}
	if ev.Err != core.DiskOK && p.kind == ioWindow {
		r.split(p.slot, out)
		return
	}
	if ev.Err != core.DiskOK {
		r.fail(ctx, r.failedIO(p, ev.Err), out)
		return
	}
	switch p.kind {
	case ioStart:
		r.onStart(ctx, p.lba, out)
	case ioRepairSync:
		r.startHeaders(ctx, out)
	case ioHeader:
		r.onHeader(ctx, p.slot, out)
	case ioWindow:
		w := &r.win[p.slot]
		w.busy, w.valid = false, true
		if r.scanning() {
			// A block that failed an earlier read, such as a segment header's, hides nothing once the scan reads it.
			r.unreadIn(w.seg, w.start, w.start+w.n)
		}
		r.pump(ctx, out)
	case ioErase:
		r.erased(ctx, p.slot, out)
	case ioMarkSync:
		r.marksSynced(ctx, out)
	case ioEraseSync:
		r.finish(out)
	}
}

func (r *Recovery) need(ctx *core.Context, w int, seg, pos, n uint32, out *Output) ([]byte, bool) {
	win := &r.win[w]
	left := r.sb.SegmentBlocks - pos
	n = min(n, left)
	r.asked = n
	if win.valid && win.seg == seg && win.start <= pos && pos+n <= win.start+win.n && !(r.asideOld && r.asideIn(seg, pos, n) >= 0) {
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
	if w == 0 {
		r.aside, r.asideOld = nil, false
	}
	count := max(n, min(win.cap, left))
	*win = window{buf: win.buf, cap: win.cap, seg: seg, start: pos, n: count, busy: true, at: ctx.Now}
	r.issue(ioWindow, w, core.Action{Kind: core.ActDiskRead, LBA: r.sb.LBA(seg, pos), Buf: win.buf, Len: uint64(count) * core.BlockSize}, out)
	return nil, false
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
	r.follow = slices.DeleteFunc(r.follow, func(f followSeg) bool {
		return f.seq < r.nextSeq && (r.segs[f.segment].state != segUsed || f.seq < r.segs[f.segment].seq)
	})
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
		h, _, err := r.header(ctx, s, img, Place{LogID: r.sb.LogID, Seq: p.seq, Offset: 1}, r.scratch[:0], out)
		r.followed(s, p.seq, h, err)
		r.fi++
	}
	r.startQuarantine(ctx, out)
}

func (r *Recovery) startQuarantine(ctx *core.Context, out *Output) {
	if r.phase != recFailed && r.applyTable(ctx, out) {
		r.loaded(out)
	}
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
	if !r.pieceStep {
		d, st := r.readRecord(ctx, pos.Segment, pos.Block, out)
		if st == readPending {
			return
		}
		i := slices.IndexFunc(d.Entries, func(e Entry) bool { return e.Kind == EntryBlob && e.BlobKind == BlobManifest })
		if st == readBad || d.Record.LSN != pos.LSN || i < 0 {
			r.fail(ctx, r.badRead(pos.Segment, pos.Block, pos.LSN), out)
			return
		}
		pieces, rest, err := DecodeManifestPiece(d.Payload(i))
		if err != nil || slices.ContainsFunc(pieces[:len(pieces)-1], func(p []BlobRef) bool { return len(p) == 0 }) {
			r.fail(ctx, laterOr(err, &CorruptError{LSN: pos.LSN}), out)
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
				r.fail(ctx, r.badRead(list[r.pi].Segment, list[r.pi].Block, pos.LSN), out)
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
		r.fail(ctx, laterOr(err, &CorruptError{LSN: pos.LSN}), out)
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
			r.fail(ctx, r.badRead(ref.Segment, ref.Block, ref.LSN), out)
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
	if len(r.aside) > 0 {
		// Replay learns itself of a block it needs.
		r.aside, r.win[0].valid = nil, false
	}
	if r.mode != ModeRebuild && r.hasManifest {
		r.minReplay = replayFloor(&r.manifest)
	}
	r.expected, r.filled = r.minReplay+1, r.minReplay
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
	if err := poolFits(ctx.Pool, recoveryBytes(r.cfg, lanes)); err != nil {
		r.fail(ctx, err, out)
		return nil
	}
	r.early = r.reopenedFirst()
	r.lanes, r.landed = make([]laneScan, lanes), map[uint64]landing{}
	for i := range r.lanes {
		segs := r.replaySegments(i)
		r.lanes[i] = laneScan{segs: segs, laterFirst: r.laterFirsts(segs), pos: 1}
		if len(r.lanes[i].segs) > 0 && !r.window(ctx, i, r.maxHeader, out) {
			return nil
		}
	}
	r.pumpReplay(ctx, out)
	return nil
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
// data in the log is checked once every lane, and every segment a round in flight opened again
// (pumpQuarantine), has ended without one.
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
			if st.hasHead && (x == nil || st.head.Record.LSN < x.head.Record.LSN || st.head.Record.LSN == x.head.Record.LSN && st.head.over(&x.head)) {
				x, merge = st, i > laneMeta
			}
		}
		if x == nil && r.qi < r.early {
			r.phase = recQuarantine
			r.pumpQuarantine(ctx, out)
			return
		}
		if len(r.held) > 0 {
			h := &r.held[0]
			torn := false
			if r.waits(&h.d) {
				if x != nil {
					r.hold(x, merge)
					continue
				}
				if r.unsure(&h.d) {
					st := r.checkSlots(ctx, h, out)
					if st == readPending {
						return
					}
					torn = st == readBad
				}
			}
			r.take(ctx, &h.d, h.seg, h.block, h.merge, torn, out)
			r.held[0] = heldRecord{}
			r.held = r.held[1:]
			continue
		}
		if x == nil {
			if r.checkKept(ctx, out) {
				r.startScan(ctx, out)
			}
			return
		}
		if r.waits(&x.head) {
			r.hold(x, merge)
			continue
		}
		r.take(ctx, &x.head, x.headSeg, x.headBlock, merge, false, out)
		x.hasHead = false
	}
}

// advance searches the rest of a segment after a block that holds no valid record, so damage
// cannot hide the records behind it.
func (r *Recovery) advance(ctx *core.Context, s int, out *Output) {
	st := &r.lanes[s]
	for !st.hasHead && !st.done && st.until == 0 && r.phase == recReplay {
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
			if r.again(ctx, s, seg, pos, img[:core.BlockSize], r.isUnread(seg, pos, pos+1), out) {
				continue
			}
			if !r.isUnread(seg, pos, pos+1) {
				if healed, ok := r.healed(ctx, s, seg, pos, seq, false, out); !ok {
					return
				} else if healed {
					continue
				}
			}
			r.noHeader(s, seg, pos, r.placeRot(img, place, left), img)
			st.searching, st.pos = true, pos+1
			continue
		}
		if img, ok = r.need(ctx, s, seg, pos, p.headerBlocks, out); !ok {
			return
		}
		hdr := img[:min(len(img), int(p.headerBlocks)*core.BlockSize)]
		damaged := sectorSum(hdr) != [sectorSize]byte{}
		if damaged && r.again(ctx, s, seg, pos, hdr, r.isUnread(seg, pos, pos+p.headerBlocks), out) {
			continue
		}
		if _, err := checkedHeader(img); err != nil && !r.isUnread(seg, pos, pos+p.headerBlocks) {
			if healed, ok := r.healed(ctx, s, seg, pos, seq, false, out); !ok {
				return
			} else if healed {
				continue
			}
		}
		h, rot, err := r.header(ctx, seg, img, place, st.ents[:0], out)
		if r.phase == recFailed {
			return
		}
		if err != nil {
			if r.again(ctx, s, seg, pos, hdr, r.isUnread(seg, pos, pos+p.headerBlocks), out) {
				continue
			}
			r.badHeader(s, seg, pos, cmp.Or(rot, r.placeRot(img, place, left)), img)
			st.searching, st.pos = true, pos+1
			continue
		}
		if h.headerless {
			// Like the zeros it stands for: a round behind it may have been acknowledged.
			r.noHeader(s, seg, pos, 0, nil)
			st.searching, st.pos = true, pos+1
			continue
		}
		if damaged {
			r.healPadding(seg, pos, h.raw)
		}
		n := uint32(h.Layout.Blocks())
		if img, ok = r.need(ctx, s, seg, pos, n, out); !ok {
			return
		}
		if h.Doubt {
			r.keepRebuilt(seg, pos)
			r.passMark(st, seg, pos, &h)
			continue
		}
		rebuilt := r.rebuiltAt(seg, pos) != nil
		if rebuilt && h.Record.LSN <= st.lastLSN {
			r.noHeader(s, seg, pos, 0, nil)
			r.halves = append(r.halves, foundHeader{segment: seg, block: pos})
			st.searching, st.pos = true, pos+1
			continue
		}
		unread := r.isUnread(seg, pos+h.Layout.HeaderBlocks+h.writeBlocks(), pos+n)
		if unread && r.again(ctx, s, seg, pos, img[:core.BlockSize], true, out) {
			continue
		}
		r.placeHoles(s, h.Record.LSN)
		if !rebuilt {
			r.settleMarks(st, h.Record.LSN)
		}
		lsn, before := h.Record.LSN, r.behindOutranked(seg, pos)
		if !before {
			r.maxDurable = max(r.maxDurable, h.Record.Durable)
		}
		d, err := decodeRotten(img, place, left, st.ents[:0])
		if err == nil && !r.slotsValid(&d, seg) {
			err = ErrMalformed
		}
		bad := hole{lane: s, seg: seg, block: pos}
		if err != nil || unread {
			bad.block, bad.img = r.badBlob(&h, img, seg, pos)
		}
		err = r.claim(&d, seg, pos, h.Layout.HeaderBlocks, h.writeBlocks(), n, err)
		d.rebuilt = rebuilt
		if !before {
			r.maxKnown = max(r.maxKnown, lsn)
		}
		r.landed[lsn] = landedWhole
		st.tail = append(st.tail, tailRecord{seg: seg, lsn: lsn, end: pos + n})
		st.pos = pos + n
		if err != nil {
			r.badData(bad, lsn, blobLost(&d, err))
		}
		stale := err == nil && (before || d.Record.Durable < st.known || r.outrun(st, &d))
		switch {
		case err != nil || stale || lsn <= st.lastLSN && d.knows() <= st.known:
			if stale {
				r.segs[seg].outranked = pos
				st.tail = st.tail[:len(st.tail)-1] // No lane goes on behind it.
				if r.loseOutranked(&d, seg) {
					break
				}
			}
			f := foundHeader{segment: seg, block: pos, lsn: lsn, repeat: err == nil && !stale, unread: d.unread, mark: r.blobDoubt(&d, err)}
			if errors.Is(err, ErrBadChecksum) {
				f.proof = h.marked(doubtMagic)
			}
			r.found = append(r.found, f)
		case lsn <= r.minReplay:
			if i := len(st.tail) - 2; pos > 1 && (i < 0 || st.tail[i].seg != seg || st.tail[i].end != pos) {
				r.segs[seg].gap = true
			}
			st.lastLSN = lsn
			r.known = max(r.known, d.knows())
		default:
			st.lastLSN, st.known = lsn, d.knows()
			st.head, st.headSeg, st.headBlock, st.hasHead, st.headImg = d, seg, pos, true, img[:n*core.BlockSize]
		}
	}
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
	if l.unopened = !r.cfg.Plants.LSNsGivenAgain; l.unopened {
		// Past each a round in flight may have opened a segment at, unseen: at most one an LSN, since the start before.
		l.nextSeq = max(l.nextSeq, l.nextLSN*openSeqs)
	}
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
	l.unnamed = r.unnamed()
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
	l.marks = r.heldMarks(l)
	var unseen []uint64
	for s := range r.segs {
		if r.segs[s].blank && l.free[s/64]&(1<<(s%64)) != 0 {
			if unseen == nil {
				unseen = make([]uint64, len(l.free))
			}
			unseen[s/64] |= 1 << (s % 64)
		}
	}
	l.look.left, l.look.from = unseen, r.nextSeq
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
