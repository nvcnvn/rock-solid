package main

import (
	"bytes"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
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
		sock := filepath.Join(t.TempDir(), "holder.sock")
		l, err := fuse.Listen(sock)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Close() })
		go func() { _ = fuse.NewHolder().Serve(l) }()
		m, pr, ctx := adoptedMount(t, sock)
		told, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { told.Close(); w.Close() })
		m.heldTo = heldTo(w.Fd())
		m.hold(ctx, pr)
		<-m.holding
		m.mail.run(ctx, &core.Event{Kind: core.EvTimer, Timer: mailTimer})
		if got, err := fuse.Take(sock, m.path); err != nil || len(got) != 2 {
			t.Fatalf("not held: %v, %v", got, err)
		} else {
			closeFds(got)
		}
		if !reachable {
			_ = l.Close()
			_ = os.Remove(sock)
		}
		m.SetSession(ctx, 8, core.TickFromDuration(time.Second), nil)
		b := make([]byte, 3)
		_ = told.SetReadDeadline(time.Now().Add(5 * time.Second))
		if n, err := io.ReadFull(told, b[:2]); string(b[:n]) != "10" {
			t.Fatalf("with the holder reachable %v the mounter is told %q (%v), want held, then not", reachable, b[:n], err)
		}
		if reachable {
			if got, err := fuse.Take(sock, m.path); err != nil || len(got) != 0 {
				closeFds(got)
				t.Fatalf("still held after the state write failed: %v, %v", got, err)
			}
		}
		if _, err := m.Serve(ctx, nil); (err == nil) != reachable {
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
	if _, _, err := m.adoptFds(&ctx, pr, []int{fds[1], sfd}); !errors.Is(err, fsclient.ErrParams) {
		t.Fatalf("adopted another daemon's parameters: %v", err)
	}
	if pr.Cfg.Resume != 0 || pr.Cfg.Incarnation != 0 || pr.Mounted() {
		t.Fatalf("a failed adoption resumes session %d under incarnation %d", pr.Cfg.Resume, pr.Cfg.Incarnation)
	}
}

// The adoption's log line counts each file with lost writes once, however many handles it has open, and not
// again at the next restart, whose predecessor lost nothing: its handles stay Lost until their own fsync.
func TestAdoptedLossesCountsAFileOnce(t *testing.T) {
	handles := []fsclient.Handle{{Fh: 1, Ino: 5, Lost: true}, {Fh: 2, Ino: 5, Lost: true}, {Fh: 3, Ino: 6, Lost: true, Unkept: true}, {Fh: 4, Ino: 7, Wrote: true}}
	for _, c := range []struct {
		what       string
		unreported []fsclient.Unreported
		kept       bool
		want       int
	}{
		{"the crash that lost them", nil, false, 2},
		{"a later one, no fsync yet", []fsclient.Unreported{{Ino: 5}, {Ino: 6}}, false, 0},
		{"a later one, an fsync through another handle told of file 5's", []fsclient.Unreported{{Ino: 5, Fh: fsclient.Told}}, false, 1},
		{"file 5's old loss is one handle's to report, and it lost writes again", []fsclient.Unreported{{Ino: 5, Fh: 2}}, false, 2},
		{"a crash that kept all writes but those of file 6, which had no entry", nil, true, 1},
	} {
		if n := adoptedLosses(handles, c.unreported, c.kept); n != c.want {
			t.Errorf("%s: %d files lost writes, want %d", c.what, n, c.want)
		}
	}
}

// adoptedMount is a mount adopted from a predecessor, on a datagram pair standing in for
// /dev/fuse, whose holder listens at sock, with its process and a context; the kernel holds handles.
func adoptedMount(t *testing.T, sock string, handles ...fsclient.Handle) (*mount, *node.Process, *core.Context) {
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
	ctx := &core.Context{Now: 1, Pool: core.NewPool([][]byte{make([]byte, 4<<20)}, 0)}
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
	st := fuse.State{Session: 7, Params: fuseproto.Params{Kernel: in, Daemon: o}, Handles: handles}
	if err := m.Adopt(ctx, fuse.Device{Fd: fds[1]}, &st, int(readOnly.Fd()), 9); err != nil {
		t.Fatal(err)
	}
	return m, pr, ctx
}

// A landed hold's connection closing, as its holder exits, mails the loop the process's
// HolderLost, so the process holds the mount again HoldRetry later; nothing is mailed while the
// holder lives.
func TestAHolderThatExitsMailsHolderLost(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("the holder answers root peers only")
	}
	sock := filepath.Join(t.TempDir(), "holder.sock")
	l, err := fuse.Listen(sock)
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
		b, oob := make([]byte, 4096), make([]byte, unix.CmsgSpace(4*8))
		_, oobn, _, _, _ := c.ReadMsgUnix(b, oob)
		if msgs, err := unix.ParseSocketControlMessage(oob[:oobn]); err == nil {
			for _, msg := range msgs {
				fds, _ := unix.ParseUnixRights(&msg)
				closeFds(fds)
			}
		}
		const holderVersion, answerOK = 1, 0
		_, _ = c.Write([]byte{holderVersion, answerOK})
		<-exit
	}()
	m, pr, ctx := adoptedMount(t, sock)
	told, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { told.Close(); w.Close() })
	m.heldTo = heldTo(w.Fd())
	says := func(want byte) {
		b := []byte{0}
		_ = told.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := told.Read(b); err != nil || b[0] != want {
			t.Fatalf("the mounter is told %q (%v), want %q", b, err, want)
		}
	}
	m.hold(ctx, pr)
	<-m.holding
	says('1')
	deadline := time.Now().Add(5 * time.Second)
	for !m.mail.waiting.Load() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	m.mail.run(ctx, &core.Event{Kind: core.EvTimer, Timer: mailTimer})
	time.Sleep(100 * time.Millisecond)
	if m.mail.waiting.Load() {
		t.Fatal("a call was mailed while the holder lives")
	}
	close(exit)
	says('0')
	deadline = time.Now().Add(5 * time.Second)
	for !m.mail.waiting.Load() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	m.mail.mu.Lock()
	fs := m.mail.fs
	m.mail.mu.Unlock()
	if len(fs) != 1 || reflect.ValueOf(fs[0]).Pointer() != reflect.ValueOf(pr.HolderLost).Pointer() {
		t.Fatalf("the holder exited and the loop was mailed %d calls, not the process's HolderLost", len(fs))
	}
	m.mail.run(ctx, &core.Event{Kind: core.EvTimer, Timer: mailTimer})
}

// A stop held to its limit by a file still open on the unmounted mount, with no commit owed, logs that
// and the file; one whose mount is still in place, or whose connection ended, logs nothing.
func TestAStopHeldByAnOpenFileOfAnUnmountedMountNamesIt(t *testing.T) {
	for _, detached := range []bool{true, false} {
		var b bytes.Buffer
		log.SetOutput(&b)
		t.Cleanup(func() { log.SetOutput(os.Stderr) })
		m, pr, ctx := adoptedMount(t, "", fsclient.Handle{Fh: 2, Ino: 0x9a}, fsclient.Handle{Fh: 3, Ino: 0x9a})
		stopped := 0
		m.stop, m.detached = func() { stopped++ }, detached
		pr.Steps = []node.Step{node.StepStop}
		m.do(ctx, pr)
		if stopped != 1 || strings.Contains(b.String(), "files still open on the unmounted mount: inodes [0x9a]") != detached {
			t.Errorf("detached %v: stopped %d times, log %q", detached, stopped, b.String())
		}
	}
}
