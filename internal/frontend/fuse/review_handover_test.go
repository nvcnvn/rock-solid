package fuse

import (
	"slices"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
)

// A daemon that adopted a state naming a loss writes that loss in its own next state, before any
// session gave it a machine too: nothing else checks that Adopt hands the losses on, or that the
// state written carries them.
func TestReviewAnAdoptingDaemonWritesTheLossesOn(t *testing.T) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fds[0]); _ = unix.Close(fds[1]) })
	if err := unix.SetNonblock(fds[1], true); err != nil {
		t.Fatal(err)
	}
	ctx := core.Context{Pool: core.NewPool([][]byte{make([]byte, 4<<20)}, 0)}
	in := fuseproto.InitIn{Major: 7, Minor: 45, MaxReadahead: 128 << 10, Flags: fuseproto.FlagParallelDirops}
	o, _ := fsclient.Negotiate(&in)
	st := State{Seq: 5, Session: 7, Params: fuseproto.Params{Kernel: in, Daemon: o}, Unreported: []fsclient.Unreported{{Ino: 9}}}
	state := tempState(t)
	d := New(Config{Volume: 1, Pool: 1, Inc: 1})
	if err := d.Adopt(&ctx, Device{Fd: fds[1]}, &st, state, 9); err != nil {
		t.Fatal(err)
	}
	d.writeState()
	if got, err := ReadState(state); err != nil || !slices.Equal(got.Unreported, st.Unreported) {
		t.Fatalf("the adopting daemon's state names losses %+v, %v; want %+v", got.Unreported, err, st.Unreported)
	}
}
