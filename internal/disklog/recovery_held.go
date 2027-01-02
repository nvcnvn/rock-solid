package disklog

import (
	"cmp"
	"errors"
	"fmt"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// heldRecord is a record replay copied out of its lane's window to read past it: a record that
// may be one of the rounds in flight, whose slot writes or a chunk block of which do not check,
// or one that follows such a record.
type heldRecord struct {
	d       DecodedRecord
	seg     uint32
	block   uint32
	merge   bool
	checked int
}

// unsure reports a record next in the chain, or past missing LSNs that pass as lost, that may not have landed whole:
// it writes slots, has a bad chunk block or a header whose first sector was rebuilt, and no header found so far names it durable or lies commit_depth or
// more LSNs past it, so its round may have been in flight. A slot freed after its record is
// held until a header names that record durable, so its data is never checked against a later
// write.
func (r *Recovery) unsure(d *DecodedRecord) bool {
	lsn := d.Record.LSN
	return !r.gapped && lsn >= r.expected && r.passes(lsn) && !(r.trustTorn && lsn > r.expected) && (d.Layout.SlotBlocks > 0 || d.rot || d.rebuilt) &&
		lsn > r.maxDurable && lsn > r.manifestPos.LSN && lsn+uint64(r.cfg.CommitDepth) > r.maxKnown
}

// waits reports a record replay holds to read past it: one unsure, or one past a missing LSN no
// header found so far vouches for, which a later header may yet show lost rather than torn, or that has no place yet, while a dead header behind
// a record held may still stand for it (standsFor).
func (r *Recovery) waits(d *DecodedRecord) bool {
	lsn := d.Record.LSN
	if r.gapped {
		return false
	}
	if r.unsure(d) || !r.passes(lsn) {
		return true
	}
	g := r.unplaced(lsn)
	return g < lsn && (len(r.held) == 0 || r.held[len(r.held)-1].d.Record.LSN < g+r.holdPast())
}

// holdPast is how many LSNs past a missing one with no place replay holds records for a dead header of it, and so how many records at most.
func (r *Recovery) holdPast() uint64 { return 4 * uint64(r.cfg.CommitDepth) }

// unplaced is the first LSN missing before found record lsn with no place found so far to be lost at, lsn for none.
func (r *Recovery) unplaced(lsn uint64) uint64 {
	g := r.expected
	if g < lsn {
		was := slices.Clone(r.holes)
		for g < lsn && r.fillHole(g) {
			g++
		}
		copy(r.holes, was)
	}
	return g
}

// passes reports that every LSN missing before found record lsn is vouched for, as all but the last commit_depth-1 are, or given up by an earlier start.
func (r *Recovery) passes(lsn uint64) bool {
	for g := max(r.expected, lsn-min(lsn, uint64(r.cfg.CommitDepth)-1)); g < lsn; g++ {
		if !r.vouched(g) && !r.gaveUp(g) {
			return r.oneWord && r.vouched(r.expected)
		}
	}
	return true
}

// vouched reports a missing LSN g that was durable, by the tail rule: a header found names it
// durable or lies commit_depth or more LSNs past it, or a segment header names a manifest at or
// past it; or g may have been, as its header landed and rotted since.
func (r *Recovery) vouched(g uint64) bool {
	return r.maxDurable >= g || r.maxKnown >= g+uint64(r.cfg.CommitDepth) || r.manifestPos.LSN >= g || r.rotted(g)
}

// Lost is the first LSN of a durable record replay passed because no read found it, 0 for none.
func (r *Recovery) Lost() uint64 {
	if len(r.lost) == 0 {
		return 0
	}
	return r.lost[0].LSN
}

// LostRecord is a durable record replay passed as lost: its LSN, and the entries of its header
// when that checked and only a blob block failed, nil when no header of it was read, so what it
// held is unknown.
type LostRecord struct {
	LSN     uint64
	Entries []Entry
}

// LostRecords is the records replay passed as lost so far, in LSN order: during the replay, every
// one before the LSN of the last Replayed event.
func (r *Recovery) LostRecords() []LostRecord { return r.lost }

// hold copies a lane's head out of the lane's window, so the lane reads on.
func (r *Recovery) hold(x *laneScan, merge bool) {
	img := slices.Clone(x.headImg)
	place := Place{LogID: r.sb.LogID, Seq: r.segs[x.headSeg].seq, Offset: x.headBlock}
	d, err := decodeRotten(img, place, r.sb.SegmentBlocks-x.headBlock, nil)
	if err != nil {
		panic(fmt.Sprintf("disklog: a record that decoded in its window does not decode copied: %v", err))
	}
	d.rot, d.unread, d.rebuilt = x.head.rot, x.head.unread, x.head.rebuilt
	r.held = append(r.held, heldRecord{d: d, seg: x.headSeg, block: x.headBlock, merge: merge})
	x.hasHead = false
}

// checkSlots reads each slot a held record writes and checks every block against its checksum, up to the first
// that fails its read; a record with a bad chunk block, which no header named durable, is torn.
func (r *Recovery) checkSlots(ctx *core.Context, h *heldRecord, out *Output) readState {
	if h.d.rot || h.d.rebuilt {
		return readBad
	}
	w := len(r.lanes)
	if !r.window(ctx, w, max(r.maxHeader, core.BlocksPerChunk), out) {
		return readPending
	}
	for ; h.checked < len(h.d.Entries); h.checked++ {
		e := &h.d.Entries[h.checked]
		if e.Kind != EntrySlot {
			continue
		}
		pos := uint32(e.Slot) * core.BlocksPerChunk
		if r.isUnread(e.Segment, pos, pos+core.BlocksPerChunk) {
			return readBad
		}
		img, ok := r.need(ctx, w, e.Segment, pos, core.BlocksPerChunk, out)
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

// split reads a window whose read failed again a block at a time, so that one bad block
// fails only itself. A block whose own read fails reads as zeros, which no record header
// decodes as, and is kept in unread until replay finds it among a record's data blocks; one
// it never finds there may hide a record, and fails recovery. Before replay it is kept in aside, for the record the window was read for.
func (r *Recovery) split(w int, out *Output) {
	r.win[w].next = 0
	r.readOne(w, out)
}

// takeWindow gives window i a buffer of blocks blocks and one of a block to read it again a block
// at a time, unless it has them; recoveryBytes counts both.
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
	for i, b := range r.one {
		if b != core.NoBuf {
			ctx.Pool.Free(b)
			r.one[i] = core.NoBuf
		}
	}
}

func (r *Recovery) takeWindow(ctx *core.Context, i int, blocks uint32) error {
	for len(r.win) <= i {
		r.win, r.one = append(r.win, window{}), append(r.one, core.NoBuf)
	}
	if r.win[i].buf != core.NoBuf {
		return nil
	}
	buf, err := ctx.Pool.Alloc(int(blocks) * core.BlockSize)
	if err != nil {
		return err
	}
	r.win[i] = window{buf: buf, cap: blocks}
	r.one[i], err = ctx.Pool.Alloc(core.BlockSize)
	return err
}

// window gives scan i a read window of its own of blocks blocks, past the two recovery starts with.
func (r *Recovery) window(ctx *core.Context, i int, blocks uint32, out *Output) bool {
	if err := r.takeWindow(ctx, i, blocks); err != nil {
		r.fail(ctx, err, out)
		return false
	}
	return true
}

func (r *Recovery) readOne(w int, out *Output) {
	win := &r.win[w]
	r.issue(ioBlock, w, core.Action{Kind: core.ActDiskRead, LBA: r.sb.LBA(win.seg, win.start+win.next), Buf: r.one[w], Len: core.BlockSize}, out)
}

func (r *Recovery) onBlock(ctx *core.Context, w int, err core.DiskError, out *Output) {
	win := &r.win[w]
	dst := ctx.Pool.Bytes(win.buf)[win.next*core.BlockSize:][:core.BlockSize]
	bad := &r.unread
	if !r.scanning() {
		bad = &r.aside
	}
	if err == core.DiskOK {
		copy(dst, ctx.Pool.Bytes(r.one[w]))
		if r.scanning() {
			r.unreadIn(win.seg, win.start+win.next, win.start+win.next+1)
		}
	} else {
		clear(dst)
		lba := r.sb.LBA(win.seg, win.start+win.next)
		if !slices.Contains(*bad, lba) {
			*bad = append(*bad, lba)
		}
		if r.phase == recQuarantine {
			r.scanBad = append(r.scanBad, lba)
		}
		if r.unreadErr == nil {
			r.unreadErr = err
		}
	}
	// One bad block settles a slot (checkSlots), and each more may take a drive seconds to fail.
	settled := err != core.DiskOK && r.phase == recReplay && w == len(r.lanes)
	if win.next++; win.next < win.n && !settled {
		r.readOne(w, out)
		return
	}
	win.busy, win.valid = false, !settled
	r.pump(ctx, out)
}

// asideIn is the first in aside of n blocks from pos of seg -1 for none.
func (r *Recovery) asideIn(seg, pos, n uint32) int {
	lo := r.sb.LBA(seg, pos)
	return slices.IndexFunc(r.aside, func(l core.LBA) bool { return l >= lo && l < lo+core.LBA(n) })
}

// followed takes the header of more than one block, of sequence seq, at block 1 of segment s, or err where it does not decode. Where a block of
// it failed its read, that header may be the one sign that the segment is in use (applyTable).
func (r *Recovery) followed(s uint32, seq uint64, h RecordHeader, err error) {
	switch {
	case err == nil:
		r.noteFirst(s, h)
	case r.asideIn(s, 1, r.asked) >= 0:
		r.segs[s].first = firstRecord{unread: true, seq: seq}
	}
}

// scanning reports a phase that searches what it reads for records, so that a block whose read fails may hide one.
func (r *Recovery) scanning() bool { return r.phase == recReplay || r.phase == recQuarantine }

// RuleManifest is the UnreadError rule of a block of the manifest, or of a run it names, without which nothing says what the disk holds.
const RuleManifest = "a block of the manifest or of a run it names failed its read"

// badRead is the error of the manifest's or run's record at block of seg that does not check: the first block of what reading it asked for
// that failed its read, else that lsn is corrupt.
func (r *Recovery) badRead(seg, block uint32, lsn uint64) error {
	k := r.asideIn(seg, block, r.asked)
	if k < 0 {
		return &CorruptError{LSN: lsn}
	}
	return &UnreadError{Rule: RuleManifest, LBA: r.aside[k], Err: r.unreadErr}
}

// unreadIn drops the blocks from first to before end of seg whose own read failed, reporting
// whether there were any.
func (r *Recovery) unreadIn(seg, first, end uint32) bool {
	lo, hi := r.sb.LBA(seg, first), r.sb.LBA(seg, end)
	n := len(r.unread)
	r.unread = slices.DeleteFunc(r.unread, func(l core.LBA) bool { return l >= lo && l < hi })
	return len(r.unread) < n
}

// claim judges the data blocks of the record at pos of seg whose own read failed as blocks
// that fail their checksum: a chunk block's makes the record rot, a blob block's fails its
// decode. Either marks the record unread.
func (r *Recovery) claim(d *DecodedRecord, seg, pos, headerBlocks, writes, blocks uint32, err error) error {
	if len(r.unread) == 0 {
		return err
	}
	data := pos + headerBlocks
	chunk := r.unreadIn(seg, data, data+writes)
	blob := r.unreadIn(seg, data+writes, pos+blocks)
	d.unread = chunk || blob
	if chunk && err == nil {
		d.rot = true
	}
	if blob {
		return ErrBadChecksum
	}
	return err
}

// dropsUnread is the index in found of a record the log ends before and replay could not take, a
// block of which failed its read, -1 for none: no header past it vouched for it, but it may have
// been acknowledged before the block went bad, and with no doubt to report for it, recovery fails
// on the read error. A record replay takes reports its chunk writes in doubt instead.
func (r *Recovery) dropsUnread() int {
	return slices.IndexFunc(r.found, func(f foundHeader) bool { return f.unread && f.lsn > r.durable })
}

// RuleOutsideRecord is the UnreadError rule of a block outside any record, which may hide one.
const RuleOutsideRecord = "a block outside any record, which may hide one, failed its read"

// RulePastEnd is the UnreadError rule of a record past the log's end a block of which failed its read, which names the record's header.
const RulePastEnd = "a block of a record past the end of the log, which no doubt covers, failed its read"

// RuleHeadBlocks is the UnreadError rule of block 1 of a segment whose block 0 failed its read too, or holds no segment header,
// when nothing shows the segment holds no record replay needs.
const RuleHeadBlocks = "block 1 of a segment failed its read, block 0 shows no segment header, and nothing shows the segment holds no record replay needs"

// RuleErase is the UnreadError rule of a block past the log's end, or of a place a lost record may lie at, that recovery writes over
// before the log opens, as a later start may read an old record there: the disk took no write there, or no sync after.
const RuleErase = "a block past the end of the log, or where a lost record may lie, which recovery writes over before the log opens, was not written"

// RuleHeal is the UnreadError rule of a header with a damaged sector, which recovery writes back before the log opens, as one more
// damaged sector would cost the header: the disk took no write there, or no sync after.
const RuleHeal = "a header of the log with one damaged sector, which recovery sets right before it opens, was not written back"

// UnreadError is a disk error that failed recovery, with the rule that could not pass it and the
// block: the first that failed for a block outside any record, else the header of the record.
type UnreadError struct {
	Rule string
	LBA  core.LBA
	Err  error
}

// Error names the rule, the block and the disk error.
func (e *UnreadError) Error() string { return fmt.Sprintf("%s: block %d: %v", e.Rule, e.LBA, e.Err) }

// Unwrap is the disk error.
func (e *UnreadError) Unwrap() error { return e.Err }

// failedIO is the error an I/O recovery cannot pass fails it with: a write names the header it was to erase, mark or set right,
// and a flush the last of those it was to make durable.
func (r *Recovery) failedIO(p pendingIO, err core.DiskError) error {
	lba := p.lba
	switch p.kind {
	case ioErase:
	case ioMarkSync, ioEraseSync:
		lba = r.wrote
	default:
		return err
	}
	switch {
	case lba == 0:
		return err
	case slices.ContainsFunc(r.healing, func(f foundHeader) bool { return r.sb.LBA(f.segment, f.block) == lba }):
		return &UnreadError{Rule: RuleHeal, LBA: lba, Err: err}
	}
	return &UnreadError{Rule: RuleErase, LBA: lba, Err: err}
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

// hasFirst reports whether a used segment's block 1 holds the record written with its header.
func (info *segInfo) hasFirst() bool {
	return info.first.ok && !info.first.doubt && info.first.seq == info.seq
}

// doubt keeps the chunk writes of a record replay drops past the end of the log when it is torn,
// a chunk block of it bad or unreadable with no header vouching for it, or follows one, or a
// record an earlier recovery marked in doubt within commit_depth LSNs before it, whose mark
// landed before a crash stopped that recovery marking this one: rot and a torn write look alike
// there, so the record may have been acknowledged, and its owner reports its versions in doubt
// rather than as never logged. It returns the record's header marked in doubt,
// which endReplay writes in place of the header's erasure, nil for a record not in doubt. One with a rebuilt header and no
// chunk write puts the records within commit_depth after it in doubt, as blobDoubt does, and is erased unless it holds a decision (takes).
func (r *Recovery) doubt(d *DecodedRecord, torn bool) []byte {
	if !torn && len(r.doubted) == 0 && !r.follows(d.Record.LSN) {
		return nil
	}
	if d.rebuilt && len(appendDoubt(nil, d.Entries)) == 0 {
		r.marks = append(r.marks, d.Record.LSN)
		if !r.takes(&d.RecordHeader) {
			return nil
		}
	}
	r.noteTaken(&d.RecordHeader)
	r.doubted = appendDoubt(r.doubted, d.Entries)
	return d.marked(doubtMagic)
}

// follows reports whether lsn lies within commit_depth LSNs after a mark found so far.
func (r *Recovery) follows(lsn uint64) bool {
	return slices.ContainsFunc(r.marks, func(m uint64) bool { return m < lsn && lsn < m+uint64(r.cfg.CommitDepth) })
}

// doubtLater puts in doubt each record replay dropped with no doubt that lies within commit_depth LSNs after a mark
// only the scan of a segment read in full found, which runs after replay, and each record dropped after one in doubt
// holding writes, as doubt does.
func (r *Recovery) doubtLater() {
	doubting := false
	for i := range r.found {
		switch f := &r.found[i]; {
		case f.headerless || f.lsn <= r.durable:
		case f.later == nil:
			doubting = doubting || f.mark != nil && len(f.ents) > 0
		case doubting || r.follows(f.lsn):
			doubting = doubting || len(f.ents) > 0
			if f.mark == nil {
				f.mark = f.later
				r.doubted = append(r.doubted, f.ents...)
			}
		}
	}
}

// blobDoubt is the doubt mark of a record past the replay point that replay counts as missing
// for a blob block that fails its checksum, nil for any other: its header checked, so its chunk
// writes go in doubt as a dropped record's do, which a lost record's reach anyway. One holding
// no chunk write puts the records within commit_depth after it in doubt, as a mark found does.
func (r *Recovery) blobDoubt(d *DecodedRecord, err error) []byte {
	if !errors.Is(err, ErrBadChecksum) || d.Layout.HeaderBlocks == 0 || d.Record.LSN <= r.minReplay {
		return nil
	}
	if len(appendDoubt(nil, d.Entries)) == 0 {
		r.marks = append(r.marks, d.Record.LSN)
		if !r.takes(&d.RecordHeader) {
			return nil
		}
	}
	if mark := r.doubt(d, true); !r.cfg.Plants.DoubtInMemory {
		return mark
	}
	return nil
}

func appendDoubt(dst, es []Entry) []Entry {
	for _, e := range es {
		if e.Kind == EntryWrite || e.Kind == EntryPunch || e.Kind == EntrySlot || e.Kind == EntryWriter {
			dst = append(dst, e)
		}
	}
	return dst
}

// passMark passes a record an earlier recovery dropped and marked in doubt. Its blocks and
// slots hold nothing replay needs, so the lane reads on past it, and resumes past it too. A header that this start
// alone could read may show its LSN durable: then, with no other place for it, the mark is where a lost record lay.
func (r *Recovery) passMark(st *laneScan, seg, pos uint32, h *RecordHeader) {
	end := pos + uint32(h.Layout.Blocks())
	r.unreadIn(seg, pos, end)
	r.noteMark(seg, h)
	r.holes = append(r.holes, hole{seg: seg, block: pos, lo: h.Record.LSN, hi: h.Record.LSN, mark: true})
	r.leaveSlots(&DecodedRecord{RecordHeader: *h})
	st.tail = append(st.tail, tailRecord{seg: seg, end: end})
	st.passed = append(st.passed, h.Record.LSN)
	st.pos = end
}

// settleMarks has the marks lane st passed of LSN lsn or more, which a record of LSN lsn behind them follows, put no other record in
// doubt (follows). LSNs rise along a lane but for a start in between, so the start that left such a mark ended, with every record
// it dropped marked or erased: one within commit_depth LSNs after the mark was written since.
func (r *Recovery) settleMarks(st *laneScan, lsn uint64) {
	st.passed = slices.DeleteFunc(st.passed, func(m uint64) bool {
		if m < lsn {
			return false
		}
		if i := slices.Index(r.marks, m); i >= 0 {
			r.marks = slices.Delete(r.marks, i, i+1)
		}
		return true
	})
}

// noteMark notes a mark in doubt in segment seg, which a lane passes or a scan of a segment read in
// full finds. Its writes are in doubt again, and it is no record of the chain (the log went on from
// its LSN). Past the manifest's replay floor, no checkpoint since the restart that marked it may hold
// its doubt in the store's index, so the cleaner leaves its segment as it does one marked now (heldMarks).
func (r *Recovery) noteMark(seg uint32, h *RecordHeader) {
	r.marks = append(r.marks, h.Record.LSN)
	if !r.deafToMarks {
		r.maxDurable, r.markDurable = max(r.maxDurable, h.Record.Durable), max(r.markDurable, h.Record.Durable)
	}
	if h.Record.LSN > r.replayFrom {
		r.markSegs = append(r.markSegs, seg)
	}
	r.marked = appendDoubt(r.marked, h.Entries)
	r.noteTaken(h)
}

// headerlessMark is a header dropped under no header of its segment, marked or about to be: its LSN, its segment
// and the LSN it names durable.
type headerlessMark struct {
	lsn     uint64
	segment uint32
	durable uint64
}

// heldMarks keeps the segments holding a mark past the manifest's replay floor, a hole replay
// passed as a lost record, or that record itself where another hole passed for it, or an outranked one, from the cleaner until a checkpoint
// taken after this restart: a replay before then must find the mark or the hole again, and only the record's own header
// says what was lost. A slot segment a round in flight opened again,
// which recovery frees, it lists as used and empty instead, so that no lane or slot takes it before then.
// It keeps too the newest LSN a mark names durable that neither the manifest nor a record the log keeps names.
// It holds one headerless mark, of those naming the newest LSN durable, while only such marks vouch for a record kept
// with a rotted chunk block: each power cut before the checkpoint that ends the hold leaves another, and holding them
// all would leave it no free segment.
func (r *Recovery) heldMarks(l *Log) markState {
	var held markState
	floor := max(r.manifestPos.LSN, r.keptDurable)
	if r.markDurable > floor {
		held.durable = r.markDurable
	}
	segs := slices.Clone(r.markSegs)
	if r.keptRot > floor && len(r.headerless) > 0 {
		m := slices.MaxFunc(r.headerless, func(a, b headerlessMark) int { return cmp.Compare(a.durable, b.durable) })
		if m.durable >= r.keptRot {
			held.durable, segs = max(held.durable, m.durable), append(segs, m.segment)
			// A misread segment header leaves such a mark at block 1; read again, the lane would go on over it.
			for i := range l.lanes {
				if l.lanes[i].asm.segment == m.segment {
					l.lanes[i].asm = cursor{}
				}
			}
		}
	}
	for _, h := range r.holes {
		if h.used || h.lo == h.hi && r.isLost(h.lo) {
			segs = append(segs, h.seg)
		}
	}
	for _, s := range segs {
		held.holds = append(held.holds, markHold{segment: s, until: r.durable + 1})
		if r.segs[s].state == segFree {
			l.free[s/64] &^= 1 << (s % 64)
			l.usage[s], l.streams[s] = SegmentUsage{State: SegmentUsed}, streamOfLane(r.segs[s].lane)
		}
	}
	for i, s := range r.outrankedIn {
		h := markHold{segment: s, until: r.durable + 1}
		if next, _ := r.keptEnd(s); next == 1 && r.segs[s].live == 0 {
			h.outranked = min(r.outranked[i].LSN, r.durable)
		}
		held.holds = append(held.holds, h)
	}
	return held
}

// marking reports a record of a lane's tail that endReplay marks in doubt: the lane resumes past it.
func (r *Recovery) marking(t tailRecord) bool {
	return slices.ContainsFunc(r.found, func(f foundHeader) bool {
		return f.mark != nil && f.segment == t.seg && f.lsn == t.lsn
	})
}

// erased takes a mark or dead header written (slot 1) or an erase done (slot 0). The next mark goes out once the one before
// it has, through window 0's one-block buffer, which replay no longer reads into, so marks take no buffer of their
// own; a sync follows the last of them, before the erases if there are any, and the last erase.
func (r *Recovery) erased(ctx *core.Context, slot int, out *Output) {
	switch {
	case slot == 0:
		if r.eraseLeft--; r.eraseLeft == 0 {
			r.issue(ioEraseSync, 0, core.Action{Kind: core.ActDiskFsync}, out)
		}
	case len(r.markQueue) > 0:
		r.writeMark(ctx, out)
	case r.eraseLeft > 0 && len(r.marksLeft) == 0 && r.erasesAtOnce:
		r.eraseRest(ctx, out)
	case len(r.marksLeft) > 0 || r.eraseLeft > 0:
		r.issue(ioMarkSync, 0, core.Action{Kind: core.ActDiskFsync}, out)
	default:
		r.issue(ioEraseSync, 0, core.Action{Kind: core.ActDiskFsync}, out)
	}
}

// writeMark writes the next mark: the last block of a longer header first, whose parity sector the mark changes, so that the
// first sector never reads marked beside the parity of the header unmarked, from which its rot would bring back the record dropped.
func (r *Recovery) writeMark(ctx *core.Context, out *Output) {
	f := &r.markQueue[0]
	at := uint32(0)
	if last := uint32(len(f.mark)/core.BlockSize) - 1; last > 0 && !f.parity {
		at, f.parity = last, true
	}
	seg, block := f.segment, f.block+at
	copy(ctx.Pool.Bytes(r.one[0]), f.mark[at*core.BlockSize:][:core.BlockSize])
	if at == 0 {
		r.markQueue = r.markQueue[1:]
	}
	r.overwrite(1, seg, block, r.one[0], out)
}

func (r *Recovery) overwrite(slot int, seg, block uint32, buf core.IOBuf, out *Output) {
	r.wrote = r.sb.LBA(seg, block)
	r.issue(ioErase, slot, core.Action{Kind: core.ActDiskWrite, LBA: r.wrote, Buf: buf, Len: core.BlockSize}, out)
}

// Doubted is the chunk writes and punches of the records replay dropped as a torn tail whose
// headers checked, and of the records earlier recoveries marked so: each may have been
// acknowledged before a block of it rotted.
func (r *Recovery) Doubted() []Entry { return append(slices.Clip(r.doubted), r.marked...) }

// headerOnly takes a segment header whose read with block 1 failed and alone did not, with block 1 read alone too. Failing
// again, block 1 reads as zeros and is kept in unread, as a replay window's block that fails alone is. A first
// block with no segment header's magic may be a slot's chunk data, and its block 1 that slot's.
func (r *Recovery) headerOnly(ctx *core.Context, slot int, err core.DiskError, out *Output) {
	img, lba := ctx.Pool.Bytes(r.hdrBufs[slot])[:2*core.BlockSize], r.sb.LBA(r.slotSeg[slot], 1)
	copy(img[core.BlockSize:], img[:core.BlockSize])
	copy(img, r.headAlone[slot])
	r.headAlone[slot] = nil
	if err == core.DiskOK {
		r.onHeader(ctx, slot, out)
		return
	}
	clear(img[core.BlockSize:])
	r.unread = append(r.unread, lba)
	if string(img[:len(segmentMagic)]) != segmentMagic {
		r.slotHeads = append(r.slotHeads, lba)
	}
	if r.unreadErr == nil {
		r.unreadErr = err
	}
	r.onHeader(ctx, slot, out)
}

// headerUnread takes a segment whose first block failed its read, with block 1 read alone: a header
// that does not read is damage, and the segment suspect, unless the table or replay finds it a slot
// segment, whose first block is chunk data a read of its slot finds bad. Block 1 failing too reads
// as zeros and is kept in unread, as it may hide the segment's first record, until passHeads
// shows it holds none replay needs.
func (r *Recovery) headerUnread(ctx *core.Context, slot int, err core.DiskError, out *Output) {
	s, img := r.slotSeg[slot], ctx.Pool.Bytes(r.hdrBufs[slot])
	if err != core.DiskOK {
		clear(img[:core.BlockSize])
		r.unread = append(r.unread, r.sb.LBA(s, 1))
		r.headless = append(r.headless, s)
		if r.unreadErr == nil {
			r.unreadErr = err
		}
	}
	r.segs[s] = segInfo{state: segSuspect, damaged: true}
	r.checkFirst(ctx, s, img[:core.BlockSize], out)
	r.nextHeader(ctx, slot, out)
}

// dropSlotHeads leaves to the caller (SlotHeads) block 1 of each slot segment whose first block read with no
// segment header's magic: a bad block of the segment's first slot, which a read of that chunk finds, unless the
// drive dropped the header of a segment opened again.
func (r *Recovery) dropSlotHeads() {
	for _, l := range r.slotHeads {
		if s := uint32(l / core.LBA(r.sb.SegmentBlocks)); r.segs[s].state == segSlot && r.unreadIn(s, 1, 2) {
			r.unproven = append(r.unproven, s)
		}
	}
}

// startScan reads in full, once replay has delivered every record, the rest of the segments whose
// first block did not decode or whose block 1 holds a round in flight, except those replay found to be
// slot segments, whose first block is chunk data: a slot segment opened since the manifest would
// otherwise be read whole at every start. A slot segment whose block 1 holds a record of this log
// at NextSeq or more is read all the same: a round opened it again for records once its slots
// were freed, and if its header is damaged, durable records may follow.
func (r *Recovery) startScan(ctx *core.Context, out *Output) {
	r.markSlots()
	r.scan = slices.DeleteFunc(r.scan, r.slotSegment)
	r.dropSlotHeads()
	r.passHeads()
	r.phase, r.qPos = recQuarantine, 0
	r.pumpQuarantine(ctx, out)
}

// pumpQuarantine only collects what the segments read in full hold; whether a damaged one
// is free or quarantined depends on where replay finds the durable log ends. The segments a round
// in flight opened again, r.scan[:r.early], it reads before replay judges a held record, since a
// header there may name that record durable.
func (r *Recovery) pumpQuarantine(ctx *core.Context, out *Output) {
	pre, end := r.qi < r.early, len(r.scan)
	if pre {
		end = r.early
	}
	for r.qi < end {
		s := r.scan[r.qi]
		if r.qPos == 0 {
			r.qPos, r.scanEnd = r.firstScanned(s), 0
		}
		for r.qPos < r.sb.SegmentBlocks {
			if r.qPos == r.scanEnd && !r.scanBlank(ctx, s, out) {
				return
			}
			b, h, st := r.seek(ctx, 0, s, r.qPos, 0, true, r.scratch, out)
			r.qPos = b
			if st == seekPending {
				return
			}
			if st == seekEnd {
				break
			}
			r.noteScanned(s, b, &h)
			r.qPos = b + uint32(h.Layout.Blocks())
			if !h.Doubt {
				r.scanned = append(r.scanned, scannedRecord{tailRecord{seg: s, lsn: h.Record.LSN, end: r.qPos}, h.Record.Seq})
			}
			r.passScanned(s, b, &h)
		}
		r.qi++
		r.qPos = 0
	}
	if pre {
		r.phase = recReplay
		r.pumpReplay(ctx, out)
		return
	}
	r.endReplay(ctx, out)
}

// passScanned takes the blocks of record h at block b of segment s, read in full, whose data is not looked at: one that failed its read hides
// no other record.
func (r *Recovery) passScanned(s, b uint32, h *RecordHeader) {
	if b == 1 {
		r.scanSeq = h.Record.Seq
	} else if r.scanEnd == 0 || h.Record.Seq < r.scanSeq {
		return
	}
	r.scanEnd = b + uint32(h.Layout.Blocks())
	r.unreadIn(s, b, r.scanEnd)
	r.scanEnds = append(r.scanEnds, r.sb.LBA(s, r.scanEnd))
}

// scanBlank notes a blank (dropPastBlanks) where the last record of segment s, read in full, ends, a place recovery writes over as it does the end of a
// lane; it reports false while it reads.
func (r *Recovery) scanBlank(ctx *core.Context, s uint32, out *Output) bool {
	img, ok := r.need(ctx, 0, s, r.scanEnd, 1, out)
	if !ok {
		return false
	}
	place := Place{LogID: r.sb.LogID, Seq: r.scanSeq, Offset: r.scanEnd}
	if _, named := r.candidate(img, r.scanEnd, r.scanSeq, false); named {
		return true
	}
	r.halves = append(r.halves, foundHeader{segment: s, block: r.scanEnd, blank: true})
	// One whose read failed is a blank too: it comes before all it could pass, and still fails the start itself.
	if r.placeRot(img, place, r.sb.SegmentBlocks-r.scanEnd) == 0 {
		r.blanks = append(r.blanks, r.sb.LBA(s, r.scanEnd))
	}
	return true
}

// SlotHeads is the slot segments whose block 1 failed its read and whose block 0 failed too or holds no segment header. Recovery cannot tell
// one from a segment opened again for records once its slots were freed, whose records would be
// lost unseen: the caller fails the open unless its index, replayed, maps a slot in each.
func (r *Recovery) SlotHeads() []uint32 { return r.unproven }

// passHeads drops from unread block 1 of each segment whose blocks 0 and 1 both failed their reads
// where it hides no record replay needs: the table quarantines it, and a quarantined segment is
// opened again only once a named manifest, which recovery would have loaded, lists it free. A
// segment the table lists used proves nothing, as Free lets a lane open it again at once. A slot
// segment's is left to the caller (SlotHeads).
func (r *Recovery) passHeads() {
	for _, s := range r.headless {
		switch r.segs[s].state {
		case segSlot:
			r.unproven = append(r.unproven, s)
		case segQuarantined:
		default:
			continue
		}
		r.unreadIn(s, 1, 2)
	}
}

// firstScanned is the block a full read of segment s starts at: block 1, or past it when its
// read already failed.
func (r *Recovery) firstScanned(s uint32) uint32 {
	if slices.Contains(r.headless, s) || slices.Contains(r.unread, r.sb.LBA(s, 1)) {
		return 2
	}
	return 1
}

// scanHides reports the first unread block of a segment read in full that may hide a record. No hole stands for it, which PassLost would write
// over, so a record there would come back once it reads well: it fails recovery beside a lost record too.
func (r *Recovery) scanHides() (core.LBA, bool) {
	i := slices.IndexFunc(r.scanBad, func(l core.LBA) bool { return slices.Contains(r.unread, l) })
	if i < 0 {
		return 0, false
	}
	return r.scanBad[i], true
}

// unreadError is the error a block left in unread fails recovery with: block 1 of a segment whose
// blocks 0 and 1 both failed their reads and that passHeads could not pass, else the first block.
func (r *Recovery) unreadError() *UnreadError {
	for _, s := range r.headless {
		if lba := r.sb.LBA(s, 1); slices.Contains(r.unread, lba) {
			return &UnreadError{Rule: RuleHeadBlocks, LBA: lba, Err: r.unreadErr}
		}
	}
	return &UnreadError{Rule: RuleOutsideRecord, LBA: r.unread[0], Err: r.unreadErr}
}

// noHeader takes block pos of lane s's segment seg, where the lane's next record would start and
// no record header of the segment lies, or one of LSN rot whose place rotted (placeRot): one whose
// read failed is a hole, and one that read is a blank, past which no record of the segment was
// written whole.
func (r *Recovery) noHeader(s int, seg, pos uint32, rot uint64, img []byte) {
	lba := r.sb.LBA(seg, pos)
	if rot != 0 {
		r.badHeader(s, seg, pos, rot, img)
		return
	}
	if slices.Contains(r.unread, lba) {
		r.holes = append(r.holes, hole{lane: s, seg: seg, block: pos, unread: true, failed: true, lo: r.lanes[s].lastLSN + 1, hi: r.newestAt(s, seg, pos)})
		return
	}
	r.blanks = append(r.blanks, lba)
	if img != nil {
		r.halves = append(r.halves, foundHeader{segment: seg, block: pos, blank: true, hi: r.newestAt(s, seg, pos)})
	}
}

// dropPastBlanks drops from unread each block that lies past a blank of its segment with no record
// of the segment found ending between them. A lane writes its records end to end and a round's
// record is acknowledged only once every round before it is durable, so a record past a blank,
// where an earlier round's header never landed, was never acknowledged: a bad block there, such as
// a dead block of a segment reopened past the tail, hides nothing replay owes. A blank where a record the manifest lists should
// lie (isEnd) is no such end.
func (r *Recovery) dropPastBlanks() {
	n := core.LBA(r.sb.SegmentBlocks)
	r.unread = slices.DeleteFunc(r.unread, func(l core.LBA) bool {
		past := slices.ContainsFunc(r.blanks, func(b core.LBA) bool {
			return b < l && b/n == l/n && !r.endsBetween(b, l) && r.isEnd(uint32(b/n), uint32(b%n))
		})
		if past { // One of a round in flight would read well at a later start.
			r.halves = append(r.halves, foundHeader{segment: uint32(l / n), block: uint32(l % n)})
		}
		return past
	})
}

// isEnd reports that a blank at a block of seg can be where its records end: the newest the manifest lists for it was found, or a mark newer than that.
func (r *Recovery) isEnd(seg, block uint32) bool {
	_, met := r.keptEnd(seg)
	return met || r.pastNewest(seg, block)
}

// endsBetween reports whether a record a scan found ends after block lo and at or before hi.
func (r *Recovery) endsBetween(lo, hi core.LBA) bool {
	for i := range r.lanes {
		for _, t := range r.lanes[i].tail {
			if e := r.sb.LBA(t.seg, t.end); e > lo && e <= hi {
				return true
			}
		}
	}
	return slices.ContainsFunc(r.scanEnds, func(e core.LBA) bool { return e > lo && e <= hi })
}

// leaveSlots takes the slots a record dropped past the end of the log writes: their blocks hold
// only its data, so one that failed its read in the slot check is no loss, and their segments
// were free when its round took them, so none holds a record replay needs.
func (r *Recovery) leaveSlots(d *DecodedRecord) {
	for i := range d.Entries {
		if e := &d.Entries[i]; e.Kind == EntrySlot {
			pos := uint32(e.Slot) * core.BlocksPerChunk
			r.unreadIn(e.Segment, pos, pos+core.BlocksPerChunk)
			r.slotsLeft = append(r.slotsLeft, e.Segment)
		}
	}
}

// reopenedFirst moves to the front of the scan, in order, the segments a round in flight opened
// again, which it reads in full whatever replay finds, and counts them.
func (r *Recovery) reopenedFirst() int {
	n := 0
	for i, s := range r.scan {
		if r.reopened(s) {
			copy(r.scan[n+1:i+1], r.scan[n:i])
			r.scan[n] = s
			n++
		}
	}
	return n
}

// reopened reports a segment whose block 1 holds a record of this log at NextSeq or more: a round
// opened it again.
func (r *Recovery) reopened(s uint32) bool {
	info := &r.segs[s]
	return (info.first.ok || info.first.unread) && info.first.seq >= r.nextSeq
}

// slotSegment reports a segment the scan need not read in full, as its first block is chunk data:
// one replay found a slot segment, or an unlisted one a record dropped past the end of the log
// writes a slot of, which endReplay frees. Either is read all the same when its block 1 holds a
// record of this log at NextSeq or more: a round opened it again for records once its slots were
// freed, and if its header is damaged, durable records may follow.
func (r *Recovery) slotSegment(s uint32) bool {
	if r.reopened(s) {
		return false
	}
	info := &r.segs[s]
	return info.state == segSlot || !info.listed && info.state == segSuspect && slices.Contains(r.slotsLeft, s)
}

// Replaying reports whether recovery loaded the manifest's index and replays the records after it.
func (r *Recovery) Replaying() bool { return r.phase >= recReplay && r.phase <= recDone }

// seek finds the next record header from block pos of segment seg. A lane's search (not anySeq) also stops at a
// header that fails to decode, whose place rotted (placeRot) or whose first sector of a one-block header rebuilds, as each may hide a
// lost record of its own; the
// quarantine scan erases one past the end of the log.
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
			if !ok && !anySeq && (slices.Contains(r.unread, r.sb.LBA(seg, b)) || r.placeRot(blk, Place{LogID: r.sb.LogID, Seq: seq, Offset: b}, r.sb.SegmentBlocks-b) != 0 || r.rebuilds(blk, b, seq)) {
				return b, RecordHeader{}, seekBad
			}
			if !ok {
				continue
			}
			if b+min(p.headerBlocks, r.sb.SegmentBlocks-b) > end {
				r.need(ctx, w, seg, b, p.headerBlocks, out)
				return b, RecordHeader{}, seekPending
			}
			h, _, err := r.header(ctx, seg, blk, Place{LogID: r.sb.LogID, Seq: p.seq, Offset: b}, ents[:0], out)
			if r.phase == recFailed {
				return b, RecordHeader{}, seekPending
			}
			if err == nil {
				return b, h, seekFound
			}
			if !anySeq {
				return b, RecordHeader{}, seekBad
			}
			r.halves = append(r.halves, foundHeader{segment: seg, block: b, shows: r.shownLSN(blk)})
		}
		pos = end
	}
	return pos, RecordHeader{}, seekEnd
}

type seekState uint8

const (
	seekPending seekState = iota
	seekFound
	seekEnd
	// seekBad is a lane's search stopping at a record header that fails to decode, which the lane judges as it
	// judges one where a record ends: a hole that may hide a lost record.
	seekBad
)
