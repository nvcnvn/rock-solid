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
	if got := adoptedState(t, State{Seq: 5, Session: 7, Sleep: want}); got.Sleep != want {
		t.Fatalf("the adopted daemon's state carries sleep %+v, not its predecessor's %+v", got.Sleep, want)
	}
}

// A daemon that adopts an older copy of its predecessor's state (-adopt-older-state) writes on that
// each program with a file open may rely on a lock the copy lacks, before it serves: a second
// successor, which finds a last copy, must refuse those programs' changes too.
func TestADaemonAdoptingAnOlderStateWritesOnThatItMayLackLocks(t *testing.T) {
	for _, older := range []bool{false, true} {
		got := adoptedState(t, State{Seq: 5, Session: 7, Handles: []fsclient.Handle{{Fh: 3, Ino: 9}, {Fh: 4, Ino: 10, Unheld: true}, {Fh: 5, Ino: 11, Fenced: true}}, Older: older})
		left := map[uint64]bool{}
		for _, l := range got.Locks {
			left[l.Fh] = l.Left
		}
		if len(left) != 0 != older || older && (len(left) != 1 || !left[3]) || got.Older {
			t.Fatalf("older %v: the adopted daemon's state lists locks %+v", older, got.Locks)
		}
	}
}

// adoptedState is the state a daemon writes once it adopted st, before its first session.
func adoptedState(t *testing.T, st State) State {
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
	state := tempState(t)
	if err := d.Adopt(&ctx, Device{Fd: fds[1]}, &st, state, 9); err != nil {
		t.Fatal(err)
	}
	d.writeState()
	got, err := ReadState(state)
	if err != nil {
		t.Fatal(err)
	}
	return got
}
