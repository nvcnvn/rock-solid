package fuse

import (
	"testing"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
)

// An adopting daemon writes its predecessor's Sleep on in its own state, until a drop moves it:
// a second successor of a crash before then must still see how far the host slept.
func TestAnAdoptingDaemonWritesItsPredecessorsSleepOn(t *testing.T) {
	want := fsclient.Sleep{Slept: 5_000_000, Marker: 2, Known: true}
	d := adopting(t, State{Seq: 5, Session: 7, Sleep: want})
	d.writeState()
	if got, err := ReadState(d.state); err != nil || got.Sleep != want {
		t.Fatalf("the adopted daemon's state carries sleep %+v, %v, not its predecessor's %+v", got.Sleep, err, want)
	}
}

// adopting is a daemon that adopted st and has no session yet, its memfd still empty.
func adopting(t *testing.T, st State) *Daemon {
	t.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fds[0]); _ = unix.Close(fds[1]) })
	for _, fd := range fds {
		if err := unix.SetNonblock(fd, true); err != nil {
			t.Fatal(err)
		}
	}
	ctx := core.Context{Pool: core.NewPool([][]byte{make([]byte, 4<<20)}, 0)}
	in := fuseproto.InitIn{Major: 7, Minor: 45, MaxReadahead: 128 << 10, Flags: fuseproto.FlagParallelDirops}
	o, _ := fsclient.Negotiate(&in)
	st.Params = fuseproto.Params{Kernel: in, Daemon: o}
	d := New(Config{Volume: 1, Pool: 1, Inc: 1})
	if err := d.Adopt(&ctx, Device{Fd: fds[1]}, &st, tempState(t), 9); err != nil {
		t.Fatal(err)
	}
	return d
}
