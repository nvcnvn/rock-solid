package disklog

import (
	"encoding/binary"
	"fmt"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// StartBytes is how much of a disk's start, or all of a smaller disk, must read as zeros before a node formats it. Format trims nothing there.
const StartBytes = 64 << 20

// startBlocks is StartBytes in blocks.
const startBlocks = StartBytes / core.BlockSize

// mdMagic is the first word of an md (Linux RAID) superblock of any format.
const mdMagic = 0xa92b4efc

// NotBlankError is ErrUnrecognized on a disk with no rock-solid superblock that holds something: At is the first byte of its start that is not zero, or, with Array, where an md superblock near its end lies.
type NotBlankError struct {
	At    uint64
	Array bool
}

// Error says what lies where and how to clear it.
func (e *NotBlankError) Error() string {
	if e.Array {
		return fmt.Sprintf("%v: a Linux RAID (md) superblock lies near its end, at byte %d; if the array is no longer needed, stop the node, clear it with wipefs -a, then start again", ErrUnrecognized, e.At)
	}
	return fmt.Sprintf("%v: byte %d is not zero; if nothing on it is needed, zero its first 64 MiB, then start again", ErrUnrecognized, e.At)
}

// Is lets errors.Is match ErrUnrecognized.
func (e *NotBlankError) Is(target error) bool { return target == ErrUnrecognized }

// FirstNonZero is the index of the first byte of b that is not zero, or -1.
func FirstNonZero(b []byte) int {
	i := 0
	for ; i+8 <= len(b) && binary.LittleEndian.Uint64(b[i:]) == 0; i += 8 {
	}
	for ; i < len(b); i++ {
		if b[i] != 0 {
			return i
		}
	}
	return -1
}

// readStart reads the disk's start from lba, a window at a time, and past it the two blocks where md formats 0.90 and 1.0 put
// their superblock (0.90 in the last whole 64 KiB but one, 1.0 8 KiB before the end), which an array with a blank start still has.
func (r *Recovery) readStart(ctx *core.Context, lba core.LBA, out *Output) {
	start := core.LBA(min(startBlocks, r.diskBlocks))
	n := uint64(1)
	switch old, newer := core.LBA(r.diskBlocks&^15)-16, core.LBA(r.diskBlocks)-2; {
	case lba < start:
		n = min(uint64(r.win[0].cap), uint64(start-lba))
	case r.diskBlocks < startBlocks+32:
		r.startRead(ctx, out)
		return
	case lba <= old:
		lba = old
	case lba <= newer:
		lba = newer
	default:
		r.startRead(ctx, out)
		return
	}
	r.search.startLen = n * core.BlockSize
	r.issue(ioStart, 0, core.Action{Kind: core.ActDiskRead, LBA: lba, Buf: r.win[0].buf, Len: r.search.startLen}, out)
}

func (r *Recovery) onStart(ctx *core.Context, lba core.LBA, out *Output) {
	b := ctx.Pool.Bytes(r.win[0].buf)[:r.search.startLen]
	if lba >= startBlocks {
		if binary.LittleEndian.Uint32(b) == mdMagic {
			r.fail(ctx, &NotBlankError{At: uint64(lba) * core.BlockSize, Array: true}, out)
			return
		}
	} else if i := FirstNonZero(b); i >= 0 {
		r.fail(ctx, &NotBlankError{At: uint64(lba)*core.BlockSize + uint64(i)}, out)
		return
	}
	r.readStart(ctx, lba+core.LBA(r.search.startLen/core.BlockSize), out)
}

// startRead ends the look at a disk whose start read as zeros: it is blank unless a place of a superblock read otherwise before.
func (r *Recovery) startRead(ctx *core.Context, out *Output) {
	if r.b0Blank && r.search.blank {
		r.fail(ctx, ErrNotFormatted, out)
		return
	}
	r.fail(ctx, ErrUnrecognized, out)
}
