package fuse

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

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
	dev, err := Mount(dir, 1)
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

// The holder refuses a hold the kernel cut short, of more descriptors than it reads or a key
// longer than its buffer, keeping what the key held, and a release drops what a key holds from
// what it holds and lists.
func TestTheHolderRefusesACutHoldAndDropsAReleasedKey(t *testing.T) {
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
	var p [2]int
	if err := unix.Pipe2(p[:], unix.O_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeAll(p[:]) })
	if err := Hold(sock, "/mnt/a", p[:]); err != nil {
		t.Fatal(err)
	}
	many := make([]int, maxHeld+6)
	for i := range many {
		many[i] = p[0]
	}
	if _, _, err := ask(sock, opHold, "/mnt/a", many); !errors.Is(err, ErrHolder) {
		t.Fatalf("a hold of %d descriptors: %v", len(many), err)
	}
	if _, _, err := ask(sock, opHold, strings.Repeat("k", 5000), p[:]); !errors.Is(err, ErrHolder) {
		t.Fatalf("a hold under a 5000-byte key: %v", err)
	}
	got, err := Take(sock, "/mnt/a")
	if err != nil || len(got) != 2 {
		t.Fatalf("after the cut holds the key gave %v, %v", got, err)
	}
	closeAll(got)
	if err := Hold(sock, "/mnt/b", p[:1]); err != nil {
		t.Fatal(err)
	}
	if keys, err := List(sock); err != nil || !slices.Equal(keys, []string{"/mnt/a", "/mnt/b"}) {
		t.Fatalf("the holder lists %q, %v", keys, err)
	}
	if err := Release(sock, "/mnt/a"); err != nil {
		t.Fatal(err)
	}
	if keys, err := List(sock); err != nil || !slices.Equal(keys, []string{"/mnt/b"}) {
		t.Fatalf("after a release the holder lists %q, %v", keys, err)
	}
	if got, err := Take(sock, "/mnt/a"); err != nil || len(got) != 0 {
		t.Fatalf("a released key gave %v, %v", got, err)
	}
}

// A hold's open connection reads nothing while its holder lives and ends once the holder exits,
// which is how a daemon learns that a restarted holder holds its mount no more.
func TestAHoldsConnectionEndsWhenItsHolderExits(t *testing.T) {
	if unix.Geteuid() != 0 {
		t.Skip("the holder answers root peers only")
	}
	sock := filepath.Join(t.TempDir(), "holder.sock")
	l, err := Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	exit := make(chan struct{})
	go func() {
		c, err := l.AcceptUnix()
		if err != nil {
			return
		}
		defer c.Close()
		b, oob := make([]byte, 64), make([]byte, unix.CmsgSpace(4*maxHeld))
		_, oobn, _, _, _ := c.ReadMsgUnix(b, oob)
		fds, _ := rights(oob[:oobn])
		closeAll(fds)
		_, _ = c.Write([]byte{holderVersion, answerOK})
		<-exit
	}()
	var p [2]int
	if err := unix.Pipe2(p[:], unix.O_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeAll(p[:]) })
	c, err := HoldOpen(sock, "/mnt/a", p[:])
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	if n, err := c.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("a live holder's connection read %d, %v", n, err)
	}
	close(exit)
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if n, err := c.Read(make([]byte, 1)); n != 0 || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("an exited holder's connection read %d, %v", n, err)
	}
}

// A control message rights cannot parse fails it, and every descriptor the kernel installed for
// the others, before or after it, is closed.
func TestRightsClosesEveryDescriptorWhenAMessageFails(t *testing.T) {
	fd, err := unix.Dup(0)
	if err != nil {
		t.Fatal(err)
	}
	bad := make([]byte, unix.CmsgSpace(4))
	h := (*unix.Cmsghdr)(unsafe.Pointer(&bad[0]))
	h.Level, h.Type = unix.SOL_SOCKET, unix.SCM_CREDENTIALS
	h.SetLen(unix.CmsgLen(4))
	if _, err := rights(append(bad, unix.UnixRights(fd)...)); err == nil {
		t.Fatal("parsed a message that carries no rights")
	}
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); err != unix.EBADF {
		_ = unix.Close(fd)
		t.Fatalf("the descriptor after the failed message is open: %v", err)
	}
}
