package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/csi"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/testenv"
)

// A pod's end as the CSI node service runs it: its process stores to mapped files whose descriptors
// it closed, or closes a file of an io_uring's own table, and exits; the mounter unmounts the
// volume at once and stops its daemon. Another node's next open reads what the process wrote.
// Needs root and RS_FUSE_DIR.
func TestWhatAPodWroteLastIsSeenAfterItsVolumeIsUnmounted(t *testing.T) {
	if dir := os.Getenv("RS_POD_DIR"); dir != "" {
		var n int
		_, _ = fmt.Sscan(os.Getenv("RS_POD_FILES"), &n)
		for i := range n {
			m, err := mapped(filepath.Join(dir, fmt.Sprint(i)))
			if err != nil {
				t.Fatal(err)
			}
			copy(m, "stored")
		}
		os.Exit(0)
	}
	base0 := os.Getenv("RS_FUSE_DIR")
	switch {
	case base0 == "":
		t.Skip("RS_FUSE_DIR names no directory to mount under")
	case os.Geteuid() != 0:
		testenv.Skip(t, "mounting with allow_other needs root")
	}
	var mnts [2]string
	for i := range mnts {
		var err error
		if mnts[i], err = os.MkdirTemp(base0, "mnt"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(mnts[i]) })
	}
	dir := testDir(t)
	base := freeBase(t, 5)
	pc, _ := runCtlOn(t, dir, base, true)
	dev := filepath.Join(dir, "unmountcommit-dev")
	device(t, dev, false)
	var outs [2]output
	args := fmt.Sprintf("-ctl 1=127.0.0.1:%d -group %d", base, ctlGroup)
	storage := startNode(t, fmt.Sprintf("-node 2 %s -listen 127.0.0.1:%d -device %s -mount 1:%s", args, base+1, dev, mnts[0]), &outs[0])
	pod := &csi.Mounter{
		NodeName: "pod-node", Wait: time.Minute, Mounted: csi.Mounted, Unmount: csi.Unmount, Again: time.Second,
		Command: func(node, volume uint32, path string) *exec.Cmd {
			cmd := exec.Command(os.Args[0], "-test.run=^TestNodeProcess$", "-test.v")
			cmd.Env = append(os.Environ(), fmt.Sprintf("RS_NODE_ARGS=-recorder= -node %d %s -listen 127.0.0.1:0 -peers 2=127.0.0.1:%d -role client -mount %d:%s", node, args, base+1, volume, path))
			cmd.Stdout, cmd.Stderr = &outs[1], &outs[1]
			return cmd
		},
	}
	sock := filepath.Join(t.TempDir(), "mounter")
	serveMounter(t, sock, pod)
	cl := csi.NewMountClient(sock)
	t.Cleanup(func() {
		for _, mnt := range mnts {
			_ = csi.Unmount(mnt)
		}
	})
	if !settles(pc, func() bool {
		return onCtl(t, pc, func(_ *core.Context, c *meta.Control) bool { return hosts(c, 2, 1, 1) })
	}) {
		t.Fatalf("the node never hosted the first data group's voter; it said:\n%s", outs[0].String())
	}
	if code, said := admin(pc, "pool", "2", "-replicas", "1", "-min-live", "1", "-failure-domain", "disk", "-pg-count", "8"); code != 0 {
		t.Fatalf("the pool command exited %d: %s", code, said)
	}
	if code, said := volume(base, base+1, "-pool", "2", "-size", "1073741824"); code != 0 {
		t.Fatalf("the create exited %d: %s", code, said)
	}
	if !within(60*time.Second, func() bool { return mounted(mnts[0]) }) {
		t.Fatalf("the storage node never mounted; it said:\n%s", outs[0].String())
	}

	before := bytes.Repeat([]byte("before "), 4096/7)
	// run has a pod on a fresh mount write n files of name's directory, and reports those the other
	// node does not read as written 10 s after the mounter's unmount returned.
	run := func(t *testing.T, name string, n int, write func(dir string), unmount func() error) {
		if err := cl.Mount(context.Background(), 1, mnts[1]); err != nil {
			t.Fatalf("mount: %v\n%s", err, outs[1].String())
		}
		here, there := filepath.Join(mnts[1], name), filepath.Join(mnts[0], name)
		if err := os.Mkdir(here, 0o755); err != nil {
			t.Fatal(err)
		}
		for i := range n {
			// After a failover the leader counts 256 MiB for each session not heard from, a stopped
			// daemon's until it is fenced, so three of them fill this pool for a while.
			var err error
			if !within(2*time.Minute, func() bool {
				err = os.WriteFile(filepath.Join(here, fmt.Sprint(i)), before, 0o644)
				return !errors.Is(err, unix.ENOSPC)
			}) || err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(filepath.Join(there, fmt.Sprint(i))); err != nil || !bytes.Equal(got, before) {
				t.Fatalf("the other node read %d bytes of file %d, %v", len(got), i, err)
			}
		}
		write(here)
		start := time.Now()
		if err := unmount(); err != nil {
			t.Fatal(err)
		}
		took := time.Since(start)
		var lost []int
		within(10*time.Second, func() bool {
			lost = lost[:0]
			for i := range n {
				if got, err := os.ReadFile(filepath.Join(there, fmt.Sprint(i))); err != nil || !bytes.HasPrefix(got, []byte("stored")) {
					lost = append(lost, i)
				}
			}
			return len(lost) == 0
		})
		t.Logf("%s: %d files, unmount took %v, %d not seen", name, n, took, len(lost))
		if len(lost) != 0 {
			t.Errorf("%s: 10 s after the unmount the other node reads the old bytes of %d of %d files: %v", name, len(lost), n, lost[:min(len(lost), 20)])
		}
		_ = cl.Mount(context.Background(), 0, mnts[1])
	}
	child := func(n int) func(string) {
		return func(dir string) {
			c := exec.Command(os.Args[0], "-test.run", "^TestWhatAPodWroteLastIsSeenAfterItsVolumeIsUnmounted$")
			c.Env = append(os.Environ(), "RS_POD_DIR="+dir, fmt.Sprintf("RS_POD_FILES=%d", n))
			if out, err := c.CombinedOutput(); err != nil {
				t.Fatalf("the pod's process: %v: %s", err, out)
			}
		}
	}
	unstage := func() error { return cl.Mount(context.Background(), 0, mnts[1]) }
	for i := range 5 {
		t.Run(fmt.Sprintf("one%d", i), func(t *testing.T) { run(t, fmt.Sprintf("one%d", i), 1, child(1), unstage) })
	}
	t.Run("many", func(t *testing.T) { run(t, "many", 200, child(200), unstage) })
	// The daemon is left running: only the kernel's queue of RELEASEs is lost with the mount.
	t.Run("manyalive", func(t *testing.T) {
		run(t, "manyalive", 200, child(200), func() error { return unix.Unmount(mnts[1], unix.MNT_DETACH) })
	})
	// The owner of the file's metadata answers nothing for a second, as while it fails over.
	t.Run("slowcommit", func(t *testing.T) {
		r := newRing(t)
		run(t, "slowcommit", 1, func(dir string) {
			name, data := append([]byte(filepath.Join(dir, "0")), 0), []byte("stored in a ring")
			if e := r.do(18, 0, unix.AT_FDCWD, 0, unsafe.Pointer(&name[0]), 0, unix.O_RDWR, 1); e < 0 {
				t.Fatalf("open: %v", unix.Errno(-e))
			}
			if n := r.do(23, 1, 0, 0, unsafe.Pointer(&data[0]), uint32(len(data)), 0, 0); n != int32(len(data)) {
				t.Fatalf("write: %d", n)
			}
			_ = storage.Process.Signal(unix.SIGSTOP)
			time.AfterFunc(time.Second, func() { _ = storage.Process.Signal(unix.SIGCONT) })
			if e := r.do(19, 0, 0, 0, nil, 0, 0, 1); e < 0 {
				t.Fatalf("close: %v", unix.Errno(-e))
			}
			// The RELEASE reaches the daemon, so only its commit is in flight at the unmount.
			time.Sleep(100 * time.Millisecond)
		}, unstage)
	})
	// Control: a close that sends its FLUSH waits for the commit, so nothing is lost.
	t.Run("closed", func(t *testing.T) {
		run(t, "closed", 20, func(dir string) {
			for i := range 20 {
				f, err := os.OpenFile(filepath.Join(dir, fmt.Sprint(i)), os.O_RDWR, 0)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.WriteString("stored"); err != nil {
					t.Fatal(err)
				}
				if err := f.Close(); err != nil {
					t.Fatal(err)
				}
			}
		}, unstage)
	})
	// A daemon of its own, its mount path written another way: a stop with nothing owed ends at once.
	for i, c := range []struct {
		name string
		path func(dir string) string
	}{{"slash", func(dir string) string { return dir + "/" }}, {"link", func(dir string) string {
		link := filepath.Join(t.TempDir(), "link")
		if err := os.Symlink(dir, link); err != nil {
			t.Fatal(err)
		}
		return link
	}}} {
		t.Run(c.name, func(t *testing.T) {
			dir, err := os.MkdirTemp(base0, "mnt")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = csi.Unmount(dir); _ = os.Remove(dir) })
			var said output
			cmd := startNode(t, fmt.Sprintf("-node %d %s -listen 127.0.0.1:0 -peers 2=127.0.0.1:%d -role client -mount 1:%s", 3+i, args, base+1, c.path(dir)), &said)
			if !within(time.Minute, func() bool { return mounted(dir) }) {
				t.Fatalf("not mounted; it said:\n%s", said.String())
			}
			if _, err := os.ReadDir(dir); err != nil {
				t.Fatal(err)
			}
			ended := make(chan struct{})
			start := time.Now()
			_ = cmd.Process.Signal(unix.SIGTERM)
			go func() { _ = cmd.Wait(); close(ended) }()
			select {
			case <-ended:
				t.Logf("the stop took %v", time.Since(start))
			case <-time.After(5 * time.Second):
				t.Errorf("a stop with nothing owed did not end in 5 s; it said:\n%s", said.String())
				_ = cmd.Process.Kill()
				<-ended
			}
		})
	}
	t.Logf("the pod node's daemons said:\n%s", outs[1].String())
}

// serveMounter serves m at the Unix socket sock until the test ends.
func serveMounter(t *testing.T, sock string, m *csi.Mounter) {
	t.Helper()
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() { _ = http.Serve(l, m) }()
}
