package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/frontend/fuse"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"github.com/nvcnvn/rock-solid/internal/node"
)

// A mount whose state write fails is released from its holder before the pass's replies, so a
// successor cannot adopt an older list of its handles, and stops serving when the holder cannot
// be told.
func TestAMountWhoseStateWriteFailsIsReleasedBeforeItsReplies(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("the holder answers root peers only")
	}
	for _, reachable := range []bool{true, false} {
		fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = unix.Close(fds[0]); _ = unix.Close(fds[1]) })
		if err := unix.SetNonblock(fds[1], true); err != nil {
			t.Fatal(err)
		}
		readOnly, err := os.Open(os.DevNull)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = readOnly.Close() })
		sock := filepath.Join(t.TempDir(), "holder.sock")
		l, err := fuse.Listen(sock)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Close() })
		go func() { _ = fuse.NewHolder().Serve(l) }()
		ctx := core.Context{Now: 1, Pool: core.NewPool([][]byte{make([]byte, 4<<20)}, 0)}
		in := fuseproto.InitIn{Major: 7, Minor: 45, MaxReadahead: 128 << 10, Flags: fuseproto.FlagParallelDirops}
		o, _ := fsclient.Negotiate(&in)
		pr := &node.Process{Holder: true}
		m := newMount(nodeConfig{Mount: 1, MountPath: "/mnt/a", Holder: sock}, nil, pr)
		k, err := loop.NewEpoll("/nonexistent/vmclock0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(k.Close)
		m.mail = &mail{in: loop.New(loop.Config{Node: 2}, k, nil, m.drv).Inbox()}
		st := fuse.State{Session: 7, Params: fuseproto.Params{Kernel: in, Daemon: o}}
		if err := m.Adopt(&ctx, fuse.Device{Fd: fds[1]}, &st, int(readOnly.Fd()), 9); err != nil {
			t.Fatal(err)
		}
		m.hold(&ctx, pr)
		<-m.holding
		m.mail.run(&ctx)
		if got, err := fuse.Take(sock, m.path); err != nil || len(got) != 2 {
			t.Fatalf("not held: %v, %v", got, err)
		} else {
			closeFds(got)
		}
		if !reachable {
			_ = l.Close()
			_ = os.Remove(sock)
		}
		m.SetSession(&ctx, 8, core.TickFromDuration(time.Second), nil)
		if reachable {
			if got, err := fuse.Take(sock, m.path); err != nil || len(got) != 0 {
				closeFds(got)
				t.Fatalf("still held after the state write failed: %v, %v", got, err)
			}
		}
		if _, err := m.Serve(&ctx, nil); (err == nil) != reachable {
			t.Fatalf("with the holder reachable %v the mount serves on with %v", reachable, err)
		}
	}
}

// A mount the holder gave back that the daemon cannot adopt leaves the node to start a session of
// its own: it resumes the predecessor's session under a new incarnation only once adopted.
func TestAMountNotAdoptedLeavesTheNodeAFreshSession(t *testing.T) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fds[0]) }()
	state, err := os.CreateTemp(t.TempDir(), "state")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = state.Close() }()
	in := fuseproto.InitIn{Major: 7, Minor: 45, MaxReadahead: 128 << 10, Flags: fuseproto.FlagParallelDirops}
	o, _ := fsclient.Negotiate(&in)
	o.MaxWrite++
	if _, err := state.Write(fuse.AppendState(nil, &fuse.State{Session: 7, Params: fuseproto.Params{Kernel: in, Daemon: o}})); err != nil {
		t.Fatal(err)
	}
	sfd, err := unix.Dup(int(state.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	pr := &node.Process{Holder: true}
	m := newMount(nodeConfig{Mount: 1, MountPath: "/mnt/a"}, nil, pr)
	ctx := core.Context{Now: 5, Pool: core.NewPool([][]byte{make([]byte, 4<<20)}, 0)}
	if err := m.adoptFds(&ctx, pr, []int{fds[1], sfd}); !errors.Is(err, fsclient.ErrParams) {
		t.Fatalf("adopted another daemon's parameters: %v", err)
	}
	if pr.Cfg.Resume != 0 || pr.Cfg.Incarnation != 0 || pr.Mounted() {
		t.Fatalf("a failed adoption resumes session %d under incarnation %d", pr.Cfg.Resume, pr.Cfg.Incarnation)
	}
}
