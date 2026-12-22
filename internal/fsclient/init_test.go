package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
)

// INIT takes FUSE_PARALLEL_DIROPS and auto_inval_data from a kernel that offers everything, and
// never writeback_cache, a request timeout, FUSE over io_uring or SETXATTR_EXT; a flag the kernel
// does not offer is never taken, and another major version is refused. It raises the kernel's
// background limit of 12, which caps async direct I/O in flight.
func TestInitTakesParallelDiropsAndAutoInvalDataAndNeverWritebackOrTimeout(t *testing.T) {
	all := fuseproto.InitIn{Major: 7, Minor: 45, MaxReadahead: 128 << 10, Flags: 1<<64 - 1}
	o, err := Negotiate(&all)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []uint64{fuseproto.FlagParallelDirops, fuseproto.FlagAutoInvalData, fuseproto.FlagDoReaddirplus, fuseproto.FlagAsyncDIO, fuseproto.FlagPosixLocks, fuseproto.FlagFlockLocks, fuseproto.FlagExportSupport} {
		if o.Flags&f == 0 {
			t.Errorf("flag %#x not taken: %#x", f, o.Flags)
		}
	}
	const setxattrExt = 1 << 29
	for _, f := range []uint64{fuseproto.FlagWritebackCache, fuseproto.FlagRequestTimeout, fuseproto.FlagOverIOUring, setxattrExt} {
		if o.Flags&f != 0 {
			t.Errorf("flag %#x taken: %#x", f, o.Flags)
		}
	}
	if o.RequestTimeout != 0 || o.Major != 7 || o.Minor != 45 || o.MaxWrite != MaxWrite || o.MaxReadahead != all.MaxReadahead ||
		o.MaxBackground < 64 || o.CongestionThreshold == 0 || o.CongestionThreshold > o.MaxBackground {
		t.Errorf("INIT answered %+v", o)
	}
	none := fuseproto.InitIn{Major: 7, Minor: 45}
	if o, _ := Negotiate(&none); o.Flags != 0 {
		t.Errorf("flags taken that the kernel did not offer: %#x", o.Flags)
	}
	if _, err := Negotiate(&fuseproto.InitIn{Major: 8}); err != ErrMajor {
		t.Errorf("major 8 answered %v", err)
	}
}

// A successor adopts a mount whose saved INIT answer is its own and refuses one that took a flag,
// a size or a version it would not.
func TestASuccessorRefusesSavedParametersOtherThanItsOwn(t *testing.T) {
	in := fuseproto.InitIn{Major: 7, Minor: 45, MaxReadahead: 128 << 10, Flags: 1<<64 - 1}
	o, err := Negotiate(&in)
	if err != nil {
		t.Fatal(err)
	}
	if err := Adopt(&fuseproto.Params{Kernel: in, Daemon: o}); err != nil {
		t.Fatalf("own parameters refused: %v", err)
	}
	for _, change := range []func(*fuseproto.Params){
		func(p *fuseproto.Params) { p.Daemon.Flags |= fuseproto.FlagWritebackCache },
		func(p *fuseproto.Params) { p.Daemon.Flags &^= fuseproto.FlagParallelDirops },
		func(p *fuseproto.Params) { p.Daemon.MaxWrite /= 2 },
		func(p *fuseproto.Params) { p.Daemon.MaxBackground /= 2 },
		func(p *fuseproto.Params) { p.Daemon.Minor-- },
		func(p *fuseproto.Params) { p.Kernel.Major = 8 },
	} {
		p := fuseproto.Params{Kernel: in, Daemon: o}
		change(&p)
		if err := Adopt(&p); err != ErrParams {
			t.Errorf("parameters %+v adopted: %v", p, err)
		}
	}
}

// A successor adopts a mount an older daemon negotiated without FUSE_ASYNC_DIO, the lock flags,
// FUSE_EXPORT_SUPPORT or a background limit, as negotiated: the kernel sends that mount's direct I/O
// synchronously, or 12 background requests at a time, keeps its locks itself and opens no handle of
// an inode it dropped, which the daemon serves all the same.
func TestASuccessorAdoptsAMountNegotiatedWithoutAsyncDIO(t *testing.T) {
	in := fuseproto.InitIn{Major: 7, Minor: 45, MaxReadahead: 128 << 10, Flags: 1<<64 - 1}
	o, err := Negotiate(&in)
	if err != nil {
		t.Fatal(err)
	}
	o.Flags &^= fuseproto.FlagAsyncDIO | fuseproto.FlagPosixLocks | fuseproto.FlagFlockLocks | fuseproto.FlagExportSupport
	o.MaxBackground, o.CongestionThreshold = 0, 0
	if err := Adopt(&fuseproto.Params{Kernel: in, Daemon: o}); err != nil {
		t.Fatalf("a mount without FUSE_ASYNC_DIO refused: %v", err)
	}
	in.Flags &^= fuseproto.FlagAsyncDIO
	o.Flags |= fuseproto.FlagAsyncDIO
	if err := Adopt(&fuseproto.Params{Kernel: in, Daemon: o}); err != ErrParams {
		t.Errorf("FUSE_ASYNC_DIO taken where the kernel did not offer it adopted: %v", err)
	}
}
