package fuse

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
)

// The holder keeps what a root daemon hands it after the daemon closed its own copies, gives the
// same open files back, and holds the latest set under a key; a key it never held gives none.
func TestTheHolderGivesBackTheDescriptorsAndStateItHolds(t *testing.T) {
	if unix.Geteuid() != 0 {
		t.Skip("the holder answers root peers only")
	}
	sock := filepath.Join(t.TempDir(), "holder.sock")
	l, err := Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() { _ = NewHolder().Serve(l) }()

	in := fuseproto.InitIn{Major: 7, Minor: 45, MaxReadahead: 128 << 10, Flags: fuseproto.FlagParallelDirops}
	o, _ := fsclient.Negotiate(&in)
	params := State{Session: 7, Params: fuseproto.Params{Kernel: in, Daemon: o}}
	state, err := NewState(&params)
	if err != nil {
		t.Fatal(err)
	}
	var p [2]int
	if err := unix.Pipe2(p[:], unix.O_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	if err := Hold(sock, "/mnt/a", []int{state}); err != nil {
		t.Fatal(err)
	}
	if err := Hold(sock, "/mnt/a", []int{p[0], p[1], state}); err != nil {
		t.Fatal(err)
	}
	closeAll([]int{p[0], p[1], state})

	got, err := Take(sock, "/mnt/a")
	if err != nil || len(got) != 3 {
		t.Fatalf("took %v, %v", got, err)
	}
	defer closeAll(got)
	if _, err := unix.Write(got[1], []byte("x")); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 1)
	if n, err := unix.Read(got[0], b); n != 1 || err != nil || b[0] != 'x' {
		t.Fatalf("the pipe given back read %d %q %v", n, b, err)
	}
	if saved, err := ReadState(got[2]); err != nil || saved != params || fsclient.Adopt(&saved.Params) != nil {
		t.Fatalf("state %+v, %v", saved, err)
	}
	if none, err := Take(sock, "/mnt/b"); err != nil || len(none) != 0 {
		t.Fatalf("a key never held gave %v, %v", none, err)
	}
}

// Through the kernel, a crash and its successor: the daemon answers INIT, hands its device and the
// negotiated parameters to the holder, reads a stat's request and dies with it unanswered; the
// mount stays, as the holder keeps the connection. The successor takes the device back, adopts
// the parameters as its own, writes FUSE_NOTIFY_RESEND, and the kernel sends the request again,
// which it answers, so the stat returns. Needs root and RS_FUSE_DIR.
func TestAHeldMountsRequestReadByADeadDaemonIsResentToItsSuccessor(t *testing.T) {
	dir := mountDir(t)
	sock := filepath.Join(t.TempDir(), "holder.sock")
	l, err := Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() { _ = NewHolder().Serve(l) }()
	dev, err := Mount(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := unix.Unmount(dir, unix.MNT_DETACH); err != nil {
			t.Errorf("unmount: %v", err)
		}
	})

	var params fuseproto.Params
	var r fuseproto.Request
	next := func() {
		buf := make([]byte, ReadBuffer)
		for {
			if _, err := unix.Poll([]unix.PollFd{{Fd: int32(dev.Fd), Events: unix.POLLIN}}, 10_000); err != nil && err != unix.EINTR {
				t.Fatal(err)
			}
			n, err := dev.Read(buf)
			if err != nil {
				t.Fatal(err)
			}
			if n > 0 && fuseproto.Decode(buf[:n], &r) == nil && r.Opcode != fuseproto.OpForget && r.Opcode != fuseproto.OpBatchForget {
				return
			}
		}
	}
	next()
	if r.Opcode != fuseproto.OpInit {
		t.Fatalf("the first request is opcode %d", r.Opcode)
	}
	o, err := fsclient.Negotiate(&r.Init)
	if err != nil {
		t.Fatal(err)
	}
	params = fuseproto.Params{Kernel: r.Init, Daemon: o}
	if err := dev.Write(fuseproto.AppendInit(nil, r.Unique, &o)); err != nil {
		t.Fatal(err)
	}
	state, err := NewState(&State{Session: 7, Params: params})
	if err != nil {
		t.Fatal(err)
	}
	if err := Hold(sock, dir, []int{dev.Fd, state}); err != nil {
		t.Fatal(err)
	}
	stat := make(chan error, 1)
	go func() {
		st, err := os.Stat(dir)
		if err == nil && st.Mode() != os.ModeDir|0o755 {
			err = fmt.Errorf("mode %v", st.Mode())
		}
		stat <- err
	}()
	next()
	closeAll([]int{dev.Fd, state})

	got, err := Take(sock, dir)
	if err != nil || len(got) != 2 {
		t.Fatalf("took %v, %v", got, err)
	}
	t.Cleanup(func() { closeAll(got) })
	saved, err := ReadState(got[1])
	if err != nil || saved.Session != 7 || fsclient.Adopt(&saved.Params) != nil {
		t.Fatalf("saved state %+v, %v", saved, err)
	}
	succ := Device{Fd: got[0]}
	if err := succ.Write(fuseproto.AppendResend(nil)); err != nil {
		t.Fatalf("FUSE_NOTIFY_RESEND: %v", err)
	}
	go func() { _ = serveRoot(succ) }()
	select {
	case err := <-stat:
		if err != nil {
			t.Fatalf("stat: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the stat the dead daemon read never returned")
	}
}
