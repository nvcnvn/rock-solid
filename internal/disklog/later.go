package disklog

import (
	"errors"
	"fmt"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// later fails recovery, before it wrote anything past the superblock, at the header at block of seg that
// failed to decode with err though its checksum holds, and reports whether it did: a later release wrote it,
// in a version or with a kind or flag this one does not know, and may have acknowledged what it says. Rot and
// a torn write fail the checksum.
func (r *Recovery) later(ctx *core.Context, err error, seg, block uint32, out *Output) bool {
	if err == nil || errors.Is(err, ErrBadMagic) || errors.Is(err, ErrBadChecksum) || errors.Is(err, ErrTruncated) {
		return false
	}
	r.fail(ctx, fmt.Errorf("%w: a later release wrote the header at LBA %d (%v); start that release on this disk, whose log this one did not change", ErrBadVersion, r.sb.LBA(seg, block), err), out)
	return true
}

// laterOr is err when it says a later release wrote the manifest, and corrupt otherwise.
func laterOr(err, corrupt error) error {
	if errors.Is(err, ErrBadVersion) {
		return err
	}
	return corrupt
}
