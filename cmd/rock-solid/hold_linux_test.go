package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/frontend/fuse"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
)

// A hold that failed, as with no holder yet, is tried again holdRetry later, so a holder started
// after the node gets the mount.
func TestAMountIsHeldByAHolderStartedAfterIt(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("the holder answers root peers only")
	}
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fds[0]); _ = unix.Close(fds[1]) })
	ctx := core.Context{Now: 1, Pool: core.NewPool([][]byte{make([]byte, 4<<20)}, 0)}
	in := fuseproto.InitIn{Major: 7, Minor: 45, MaxReadahead: 128 << 10, Flags: fuseproto.FlagParallelDirops}
	o, _ := fsclient.Negotiate(&in)
	d := fuse.New(fuse.Config{Volume: 1, Pool: 1, Inc: 1})
	if err := d.Adopt(&ctx, fuse.Device{Fd: fds[1]}, &fuse.State{Session: 7, Params: fuseproto.Params{Kernel: in, Daemon: o}}, -1, 9); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(t.TempDir(), "holder.sock")
	m := &mount{d: d, path: "/mnt/a", holder: sock}
	m.hold(&ctx)
	for end := time.Now().Add(5 * time.Second); !m.holdFailed.Load(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("a hold with no holder never failed")
		}
	}
	l, err := fuse.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() { _ = fuse.NewHolder().Serve(l) }()
	m.hold(&ctx)
	if got, err := fuse.Take(sock, m.path); err != nil || len(got) != 0 {
		t.Fatalf("held again before holdRetry: %v, %v", got, err)
	}
	ctx.Now += holdRetry
	m.hold(&ctx)
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		got, err := fuse.Take(sock, m.path)
		if err == nil && len(got) == 2 {
			for _, fd := range got {
				_ = unix.Close(fd)
			}
			return
		}
		if time.Now().After(end) {
			t.Fatalf("never held: %v, %v", got, err)
		}
	}
}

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
		m := newMount(nodeConfig{Mount: 1, MountPath: "/mnt/a", Holder: sock}, nil)
		st := fuse.State{Session: 7, Params: fuseproto.Params{Kernel: in, Daemon: o}}
		if err := m.d.Adopt(&ctx, fuse.Device{Fd: fds[1]}, &st, int(readOnly.Fd()), 9); err != nil {
			t.Fatal(err)
		}
		m.hold(&ctx)
		<-m.holding
		if got, err := fuse.Take(sock, m.path); err != nil || len(got) != 2 {
			t.Fatalf("not held: %v, %v", got, err)
		} else {
			closeFds(got)
		}
		if !reachable {
			_ = l.Close()
			_ = os.Remove(sock)
		}
		m.d.SetSession(&ctx, 8, core.TickFromDuration(time.Second), nil)
		if reachable {
			if got, err := fuse.Take(sock, m.path); err != nil || len(got) != 0 {
				closeFds(got)
				t.Fatalf("still held after the state write failed: %v, %v", got, err)
			}
		}
		if _, err := m.d.Serve(&ctx, nil); (err == nil) != reachable {
			t.Fatalf("with the holder reachable %v the mount serves on with %v", reachable, err)
		}
	}
}
