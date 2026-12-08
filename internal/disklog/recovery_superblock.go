package disklog

import (
	"errors"
	"fmt"

	"github.com/nvcnvn/rock-solid/internal/core"
)

var (
	// ErrNotFormatted reports a disk whose block 0 and superblock copy read as zeros, with no superblock where a disk of another size puts its copy, as never written.
	ErrNotFormatted = errors.New("disk holds no superblock and was never written")
	// ErrUnrecognized reports a disk with no valid superblock whose block 0 or a copy's place holds something, which only an operator may format.
	ErrUnrecognized = errors.New("disk holds no valid superblock but is not blank")
	// ErrCopyOnly matches any CopyOnlyError with errors.Is.
	ErrCopyOnly = errors.New("only the superblock copy is valid")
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

// copyScan is the search for a superblock copy when block 0 is not a valid superblock: first where a disk of this size
// puts it, then, since the device may have been resized since its format, where every other segment size does. Blank
// means the first place read as zeros and the others hold no superblock: a crash mid-format leaves the old log's
// records there, never a superblock.
type copyScan struct {
	sizeLBA core.LBA
	copy    Superblock
	copies  int
	blank   bool
	derr    core.DiskError
	version bool
}

// next moves lba to the next place to look for the copy, or reports there is none.
func (s *copyScan) next(lba *core.LBA, diskBlocks uint64) bool {
	from := *lba
	if from == s.sizeLBA {
		from = 0
	}
	for b := uint64(MinSegmentBlocks); b <= MaxSegmentBytes/core.BlockSize && b <= diskBlocks; b *= 2 {
		if c := core.LBA(b - 1); c > from && c != s.sizeLBA {
			*lba = c
			return true
		}
	}
	return false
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
		r.search, r.copyLBA = copyScan{blank: true}, 0
		if geo, err := GeometryFor(r.diskBlocks * core.BlockSize); err == nil {
			r.search.sizeLBA, r.copyLBA = geo.SuperblockCopyLBA(), geo.SuperblockCopyLBA()
		} else if !r.search.next(&r.copyLBA, r.diskBlocks) {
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
		if cerr == nil && (cp.SuperblockCopyLBA() != r.copyLBA || cp.DiskBlocks() > r.diskBlocks) {
			cerr = ErrMalformed
		}
	}
	if r.b0Err == nil {
		r.sb = r.b0
		if cerr != nil || cp != r.b0 {
			r.repair(ctx, r.copyLBA, out)
			return
		}
		r.startHeaders(ctx, out)
		return
	}
	s := &r.search
	s.blank = s.blank && (blank || r.copyLBA != s.sizeLBA && errors.Is(cerr, ErrBadMagic))
	s.version = s.version || errors.Is(cerr, ErrBadVersion)
	if derr != core.DiskOK && s.derr == core.DiskOK {
		s.derr = derr
	}
	if cerr == nil {
		s.copy, s.copies = cp, s.copies+1
	}
	if (cerr == nil && r.copyLBA == s.sizeLBA) || !s.next(&r.copyLBA, r.diskBlocks) {
		r.onScanned(ctx, out)
		return
	}
	r.issue(ioCopy, 0, core.Action{Kind: core.ActDiskRead, LBA: r.copyLBA, Buf: r.win[0].buf, Len: core.BlockSize}, out)
}

// onScanned settles a block 0 that is not a valid superblock: a single copy found, read with no error, is used, two
// are never chosen between, and the disk is blank only if block 0 is zeros and no place a copy could be holds one.
func (r *Recovery) onScanned(ctx *core.Context, out *Output) {
	s := &r.search
	var derr core.DiskError
	b0Read := !errors.As(r.b0Err, &derr)
	switch {
	case s.copies == 1 && s.derr == core.DiskOK && (!b0Read || errors.Is(r.b0Err, ErrBadChecksum) || errors.Is(r.b0Err, ErrMalformed)):
		r.sb = s.copy
		r.repair(ctx, r.sb.SuperblockLBA(), out)
	case s.copies == 1 && s.derr == core.DiskOK:
		r.fail(ctx, &CopyOnlyError{Block0: r.b0Err, Copy: s.copy}, out)
	case !b0Read:
		r.fail(ctx, derr, out)
	case s.derr != core.DiskOK:
		r.fail(ctx, s.derr, out)
	case r.b0Blank && s.blank:
		r.fail(ctx, ErrNotFormatted, out)
	case errors.Is(r.b0Err, ErrBadVersion) || s.version:
		r.fail(ctx, ErrBadVersion, out)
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
