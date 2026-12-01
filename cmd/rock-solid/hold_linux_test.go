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
