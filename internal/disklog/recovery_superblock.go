package disklog

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/nvcnvn/rock-solid/internal/core"
)

var (
	// ErrNotFormatted reports a disk as never written: block 0 and the copy where its current size puts it read as zeros, and no place another size puts it holds a superblock.
	ErrNotFormatted = errors.New("disk holds no superblock and was never written")
	// ErrUnrecognized reports a disk with no valid superblock whose block 0 or a copy's place holds something, which only an operator may format.
	ErrUnrecognized = errors.New("disk holds no valid superblock but is not blank")
	// ErrCopyOnly matches any CopyOnlyError with errors.Is.
	ErrCopyOnly = errors.New("only the superblock copy is valid")
)

// Reasons an UnusableSuperblockError gives.
const (
	ReasonRivalCopies = "superblocks at more than one place a copy can sit, which recovery never chooses between"
	ReasonShrunk      = "its superblock is for more blocks than the device has: the device shrank since its format"
	ReasonDamaged     = "its superblocks hold this format's magic but none is valid"
)

// UnusableSuperblockError is ErrUnrecognized on a disk holding rock-solid superblocks recovery cannot use, so one that held rock-solid data.
type UnusableSuperblockError struct {
	Reason string
}

// Error is ErrUnrecognized's message and the reason.
func (e *UnusableSuperblockError) Error() string { return ErrUnrecognized.Error() + ": " + e.Reason }

// Is lets errors.Is match ErrUnrecognized.
func (e *UnusableSuperblockError) Is(target error) bool { return target == ErrUnrecognized }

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

// copyScan is the search for a superblock copy when block 0 is not a valid superblock: since the device may have been
// resized since its format, it reads every place a format of any size puts the copy. A place holding superblock
// magic counts in magic, a valid copy also in copies; blank means the place the current size puts the copy reads as
// zeros and no place holds magic, as a crash mid-format leaves the old log's records at the others, never a superblock.
type copyScan struct {
	sizeLBA   core.LBA
	copy      Superblock
	copies    int
	magic     int
	oversized bool
	blank     bool
	derr      core.DiskError
	version   bool
}

// next moves lba to the next place to look for the copy, or reports there is none.
func (s *copyScan) next(lba *core.LBA, diskBlocks uint64) bool {
	for b := uint64(MinSegmentBlocks); b <= MaxSegmentBytes/core.BlockSize && b <= diskBlocks; b *= 2 {
		if c := core.LBA(b - 1); c > *lba {
			*lba = c
			return true
		}
	}
	return false
}

// onFlush reads block 0 once the flush that starts recovery has decided every write in doubt.
func (r *Recovery) onFlush(ctx *core.Context, derr core.DiskError, out *Output) {
	if derr != core.DiskOK {
		r.fail(ctx, fmt.Errorf("recovery's opening flush, which decides the writes in doubt before the log is read, failed: %w", derr), out)
		return
	}
	r.issue(ioBlock0, 0, core.Action{Kind: core.ActDiskRead, LBA: 0, Buf: r.hdrBufs[0], Len: core.BlockSize}, out)
}

func (r *Recovery) onBlock0(ctx *core.Context, derr core.DiskError, out *Output) {
	r.b0Err, r.b0Blank, r.search = nil, false, copyScan{blank: true}
	if derr != core.DiskOK {
		r.b0Err = derr
	} else if sb, err := DecodeSuperblock(ctx.Pool.Bytes(r.hdrBufs[0])); err != nil {
		r.b0Err, r.b0Blank = err, isZero(ctx.Pool.Bytes(r.hdrBufs[0])[:core.BlockSize])
	} else if r.b0 = sb; sb.DiskBlocks() > r.diskBlocks {
		r.b0Err, r.search.oversized = ErrMalformed, true
	}
	if r.b0Err == nil {
		r.copyLBA = r.b0.SuperblockCopyLBA()
	} else {
		if geo, err := GeometryFor(r.diskBlocks * core.BlockSize); err == nil {
			r.search.sizeLBA = geo.SuperblockCopyLBA()
		}
		if r.copyLBA = 0; !r.search.next(&r.copyLBA, r.diskBlocks) {
			r.onScanned(ctx, out)
			return
		}
	}
	r.issue(ioCopy, 0, core.Action{Kind: core.ActDiskRead, LBA: r.copyLBA, Buf: r.win[0].buf, Len: core.BlockSize}, out)
}

// onCopy applies the table of "Superblock repair" in docs/design/log-cleaning.md.
func (r *Recovery) onCopy(ctx *core.Context, derr core.DiskError, out *Output) {
	var cp Superblock
	cerr, blank := error(derr), false
	if derr == core.DiskOK {
		blank = isZero(ctx.Pool.Bytes(r.win[0].buf)[:core.BlockSize])
		cp, cerr = DecodeSuperblock(ctx.Pool.Bytes(r.win[0].buf))
		if cerr == nil && cp.SuperblockCopyLBA() == r.copyLBA && cp.DiskBlocks() > r.diskBlocks {
			r.search.oversized = true
		}
		if cerr == nil && (cp.SuperblockCopyLBA() != r.copyLBA || cp.DiskBlocks() > r.diskBlocks) {
			cerr = ErrMalformed
		}
	}
	if r.b0Err == nil {
		r.sb = r.b0
		if errors.Is(cerr, ErrBadVersion) && binary.LittleEndian.Uint64(ctx.Pool.Bytes(r.win[0].buf)[sbLogID:]) == r.b0.LogID && r.later(ctx, cerr, 0, r.b0.SegmentBlocks-1, out) {
			return
		}
		if cerr != nil || cp != r.b0 {
			r.repair(ctx, r.copyLBA, out)
			return
		}
		r.startHeaders(ctx, out)
		return
	}
	s := &r.search
	magic := derr == core.DiskOK && !errors.Is(cerr, ErrBadMagic)
	s.blank = s.blank && !magic && (blank || r.copyLBA != s.sizeLBA)
	s.version = s.version || errors.Is(cerr, ErrBadVersion)
	if derr != core.DiskOK && s.derr == core.DiskOK {
		s.derr = derr
	}
	if magic {
		s.magic++
	}
	if cerr == nil {
		s.copy, s.copies = cp, s.copies+1
	}
	if !s.next(&r.copyLBA, r.diskBlocks) {
		r.onScanned(ctx, out)
		return
	}
	r.issue(ioCopy, 0, core.Action{Kind: core.ActDiskRead, LBA: r.copyLBA, Buf: r.win[0].buf, Len: core.BlockSize}, out)
}

// onScanned settles a block 0 that is not a valid superblock: a copy is used only when it is the one place holding
// superblock magic and every place was read, since a damaged copy or another format's copy beside it could be the
// live one, and never over a block 0 of another log that only claims more blocks than the device, the live superblock
// of a device shrunk since its format, nor over a later release's; the disk is blank only if block 0 is zeros and the scan found it blank.
func (r *Recovery) onScanned(ctx *core.Context, out *Output) {
	s := &r.search
	var derr core.DiskError
	b0Read := !errors.As(r.b0Err, &derr)
	b0Magic := errors.Is(r.b0Err, ErrBadChecksum) || errors.Is(r.b0Err, ErrMalformed)
	alone := s.copies == 1 && s.magic == 1 && s.derr == core.DiskOK
	b0Shrunk := r.b0Err != nil && r.b0 != Superblock{}
	switch {
	case errors.Is(r.b0Err, ErrBadVersion):
		r.later(ctx, r.b0Err, 0, 0, out)
	case alone && b0Shrunk && s.copy.LogID != r.b0.LogID:
		r.fail(ctx, &UnusableSuperblockError{Reason: ReasonShrunk}, out)
	case alone && (!b0Read || b0Magic):
		r.sb = s.copy
		r.repair(ctx, r.sb.SuperblockLBA(), out)
	case alone:
		r.fail(ctx, &CopyOnlyError{Block0: r.b0Err, Copy: s.copy}, out)
	case !b0Read:
		r.fail(ctx, derr, out)
	case s.derr != core.DiskOK:
		r.fail(ctx, s.derr, out)
	case r.b0Blank && s.blank:
		r.fail(ctx, ErrNotFormatted, out)
	case s.version:
		r.fail(ctx, ErrBadVersion, out)
	case s.magic > 1:
		r.fail(ctx, &UnusableSuperblockError{Reason: ReasonRivalCopies}, out)
	case s.oversized:
		r.fail(ctx, &UnusableSuperblockError{Reason: ReasonShrunk}, out)
	case s.magic == 1 || b0Magic:
		r.fail(ctx, &UnusableSuperblockError{Reason: ReasonDamaged}, out)
	default:
		r.fail(ctx, ErrUnrecognized, out)
	}
}

func (r *Recovery) repair(ctx *core.Context, lba core.LBA, out *Output) {
	if _, err := AppendSuperblock(ctx.Pool.Bytes(r.hdrBufs[0])[:0], r.sb); err != nil {
		panic(fmt.Sprintf("disklog: a decoded superblock does not encode: %v", err))
	}
	r.issue(ioRepair, 0, core.Action{Kind: core.ActDiskWrite, LBA: lba, Buf: r.hdrBufs[0], Len: core.BlockSize}, out)
	r.issue(ioRepairSync, 0, core.Action{Kind: core.ActDiskFsync, Linked: true}, out)
}
