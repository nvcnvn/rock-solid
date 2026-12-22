package fsclient

import (
	"errors"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
)

// MaxWrite is the largest WRITE the kernel sends, and so the most data a READ asks for: 32 pages.
const MaxWrite = 128 << 10

// wanted are the INIT flags the daemon takes when the kernel offers them. Never writeback_cache,
// which hides writes from the daemon ("Client design"), a request timeout, which aborts the whole
// mount once a request outlives it ("Daemon restart and upgrade"), FUSE over io_uring, which loses
// requests in a crash, or SETXATTR_EXT, whose longer SETXATTR body the codec does not decode.
const wanted = fuseproto.FlagAsyncRead | fuseproto.FlagBigWrites | fuseproto.FlagAutoInvalData |
	fuseproto.FlagDoReaddirplus | fuseproto.FlagParallelDirops | fuseproto.FlagMaxPages | fuseproto.FlagAsyncDIO |
	fuseproto.FlagPosixLocks | fuseproto.FlagFlockLocks | fuseproto.FlagExportSupport

// optional are the flags of wanted an older daemon did not take, so a mount it negotiated without
// them is adopted as negotiated.
const optional = fuseproto.FlagAsyncDIO | fuseproto.FlagPosixLocks | fuseproto.FlagFlockLocks | fuseproto.FlagExportSupport

// maxBackground is how many background requests, async direct I/O's pieces and readahead, the
// kernel keeps at the daemon in place of its default 12: a 32-deep ring's 128 KiB pieces twice
// over, about 8 MiB of pool buffers; the congestion threshold keeps the kernel's ratio, 9 to 12.
const maxBackground = 64

// ErrMajor is an INIT of a protocol major version other than 7, the one the codec speaks.
var ErrMajor = errors.New("fsclient: the kernel speaks a FUSE major version other than 7")

// Negotiate is the daemon's answer to the kernel's INIT.
func Negotiate(in *fuseproto.InitIn) (fuseproto.InitOut, error) {
	if in.Major != 7 {
		return fuseproto.InitOut{}, ErrMajor
	}
	return fuseproto.InitOut{Major: 7, Minor: 45, MaxReadahead: in.MaxReadahead, Flags: in.Flags & wanted,
		MaxWrite: MaxWrite, TimeGran: 1, MaxPages: MaxWrite / 4096,
		MaxBackground: maxBackground, CongestionThreshold: maxBackground * 3 / 4}, nil
}

// ErrParams is a mount whose saved INIT parameters are not what this daemon answers the same
// kernel: the kernel never negotiates again, so the mount needs a remount.
var ErrParams = errors.New("fsclient: the mount's saved INIT parameters differ from this daemon's")

// Adopt checks the saved parameters of a mount another daemon negotiated: this daemon answers the
// kernel's INIT as saved, but for optional flags and a background limit the predecessor left out,
// or it refuses the mount.
func Adopt(saved *fuseproto.Params) error {
	o, err := Negotiate(&saved.Kernel)
	o.Flags &^= optional &^ saved.Daemon.Flags
	if saved.Daemon.MaxBackground == 0 {
		o.MaxBackground, o.CongestionThreshold = 0, 0
	}
	if err != nil || o != saved.Daemon {
		return ErrParams
	}
	return nil
}
