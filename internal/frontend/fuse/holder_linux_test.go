package fuse

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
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
	params := State{Session: 7, Params: fuseproto.Params{Kernel: in, Daemon: o}, Handles: []fsclient.Handle{{Fh: 3, Ino: 9, Lost: true}}}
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
	if saved, err := ReadState(got[2]); err != nil || saved.Session != params.Session || saved.Params != params.Params || !slices.Equal(saved.Handles, params.Handles) || fsclient.Adopt(&saved.Params) != nil {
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

// Each side of the holder's socket refuses a peer that is not root: a process of another uid
// neither replaces nor takes what the holder keeps, and a holder run as another uid is refused.
func TestTheHolderAndItsPeersRefuseOtherUIDs(t *testing.T) {
	switch sock := os.Getenv("RS_HOLDER_SOCK"); os.Getenv("RS_HOLDER_PEER") {
	case "hold":
		var p [2]int
		if unix.Pipe2(p[:], unix.O_CLOEXEC) != nil {
			os.Exit(4)
		}
		_ = Hold(sock, "/mnt/a", p[:])
		os.Exit(0)
	case "take":
		if got, err := Take(sock, "/mnt/a"); err == nil && len(got) > 0 {
			os.Exit(3)
		}
		os.Exit(0)
	case "serve":
		l, err := Listen(sock)
		if err != nil {
			os.Exit(4)
		}
		_ = NewHolder().Serve(l)
		os.Exit(0)
	}
	if unix.Geteuid() != 0 {
		t.Skip("needs root, to run peers as another uid")
	}
	dir, err := os.MkdirTemp("", "holder")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	exe := filepath.Join(dir, "fuse.test")
	b, err := os.ReadFile(os.Args[0])
	if err == nil {
		err = os.WriteFile(exe, b, 0o755)
	}
	if err != nil || os.Chmod(dir, 0o777) != nil {
		t.Fatal(err)
	}
	peer := func(role, sock string) *exec.Cmd {
		c := exec.Command(exe, "-test.run=^TestTheHolderAndItsPeersRefuseOtherUIDs$")
		c.Env = append(os.Environ(), "RS_HOLDER_PEER="+role, "RS_HOLDER_SOCK="+sock)
		c.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
		return c
	}

	sock := filepath.Join(dir, "root.sock")
	l, err := Listen(sock)
	if err != nil || os.Chmod(sock, 0o777) != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() { _ = NewHolder().Serve(l) }()
	var p [2]int
	if err := unix.Pipe2(p[:], unix.O_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	defer closeAll(p[:])
	if err := Hold(sock, "/mnt/a", p[:]); err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"hold", "take"} {
		if out, err := peer(role, sock).CombinedOutput(); err != nil {
			t.Fatalf("uid 65534's %s: %v %s", role, err, out)
		}
	}
	got, err := Take(sock, "/mnt/a")
	if err != nil || len(got) != 2 {
		t.Fatalf("took %v, %v", got, err)
	}
	defer closeAll(got)
	var held, given unix.Stat_t
	if unix.Fstat(p[0], &held) != nil || unix.Fstat(got[0], &given) != nil || held.Ino != given.Ino {
		t.Fatalf("the holder gave back pipe %d, root held pipe %d", given.Ino, held.Ino)
	}

	other := filepath.Join(dir, "other.sock")
	c := peer("serve", other)
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Process.Kill(); _ = c.Wait() }()
	for i := 0; ; i++ {
		if _, err := os.Stat(other); err == nil {
			break
		} else if i == 1000 {
			t.Fatal("the holder of uid 65534 never listened")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := Take(other, "/mnt/a"); !errors.Is(err, ErrHolder) {
		t.Fatalf("a take from a holder of uid 65534: %v", err)
	}
}
