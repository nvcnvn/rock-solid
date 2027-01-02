package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/testenv"
)

// ring is an io_uring of one entry with a file table of one empty slot, for direct descriptors.
type ring struct {
	fd                   int
	sqTail, cqHead, cqes unsafe.Pointer
	sqe                  []byte
}

func newRing(t *testing.T) *ring {
	t.Helper()
	p := make([]byte, 120)
	fd, _, e := unix.Syscall(unix.SYS_IO_URING_SETUP, 1, uintptr(unsafe.Pointer(&p[0])), 0)
	if e != 0 {
		testenv.Skip(t, "io_uring_setup: %v", e)
	}
	t.Cleanup(func() { _ = unix.Close(int(fd)) })
	at := func(i int) uint32 { return binary.NativeEndian.Uint32(p[i:]) }
	mem, err := unix.Mmap(int(fd), 0, 4096, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED|unix.MAP_POPULATE)
	if err != nil {
		t.Fatal(err)
	}
	sqe, err := unix.Mmap(int(fd), 0x10000000, 4096, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED|unix.MAP_POPULATE)
	if err != nil {
		t.Fatal(err)
	}
	empty := int32(-1)
	if _, _, e := unix.Syscall6(unix.SYS_IO_URING_REGISTER, fd, 2, uintptr(unsafe.Pointer(&empty)), 1, 0, 0); e != 0 {
		t.Fatalf("registering the file table: %v", e)
	}
	*(*uint32)(unsafe.Pointer(&mem[at(64)])) = 0
	return &ring{fd: int(fd), sqTail: unsafe.Pointer(&mem[at(44)]), cqHead: unsafe.Pointer(&mem[at(80)]), cqes: unsafe.Pointer(&mem[at(100)]), sqe: sqe[:64]}
}

// do runs one operation to its completion: file is the descriptor or slot, slot the table entry it
// opens or closes plus 1.
func (r *ring) do(op, flags byte, file int32, off uint64, addr unsafe.Pointer, n, opFlags, slot uint32) int32 {
	clear(r.sqe)
	r.sqe[0], r.sqe[1] = op, flags
	e := binary.NativeEndian
	e.PutUint32(r.sqe[4:], uint32(file))
	e.PutUint64(r.sqe[8:], off)
	e.PutUint64(r.sqe[16:], uint64(uintptr(addr)))
	e.PutUint32(r.sqe[24:], n)
	e.PutUint32(r.sqe[28:], opFlags)
	e.PutUint32(r.sqe[44:], slot)
	atomic.AddUint32((*uint32)(r.sqTail), 1)
	for {
		_, _, err := unix.Syscall6(unix.SYS_IO_URING_ENTER, uintptr(r.fd), 1, 1, 1, 0, 0)
		if err == 0 {
			break
		}
		if err != unix.EINTR {
			return -int32(err)
		}
	}
	runtime.KeepAlive(addr)
	head := atomic.LoadUint32((*uint32)(r.cqHead))
	res := *(*int32)(unsafe.Add(r.cqes, uintptr(head&1)*16+8))
	atomic.StoreUint32((*uint32)(r.cqHead), head+1)
	return res
}

// mapped opens path, maps its first page and closes the descriptor.
func mapped(path string) ([]byte, error) {
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	m, err := unix.Mmap(fd, 0, 4096, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		return nil, err
	}
	return m, unix.Close(fd)
}

// twoMounts mounts volume 1 on a storage node and on a client node beside it, each a process of its
// own given flags too, and returns the mounts. It skips without root and RS_FUSE_DIR.
func twoMounts(t *testing.T, flags ...string) (mnts [2]string) {
	t.Helper()
	mnts, _ = twoMountsBy(t, func(args string, out *output) { startNode(t, args, out) }, flags...)
	return mnts
}

// twoMountsBy is twoMounts whose second mount's node start runs, and a call that logs what a wait on the first mount hangs on and
// ends its daemon.
func twoMountsBy(t *testing.T, start func(args string, out *output), flags ...string) (mnts [2]string, tell func()) {
	t.Helper()
	base0 := os.Getenv("RS_FUSE_DIR")
	switch {
	case base0 == "":
		t.Skip("RS_FUSE_DIR names no directory to mount under")
	case os.Geteuid() != 0:
		testenv.Skip(t, "mounting with allow_other needs root")
	}
	for i := range mnts {
		var err error
		if mnts[i], err = os.MkdirTemp(base0, "mnt"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(mnts[i]) })
	}
	dir := testDir(t)
	base := freeBase(t, 6)
	pc, _ := runCtlOn(t, dir, base, true)
	dev := filepath.Join(dir, "two-mounts-dev")
	device(t, dev, false)
	var outs [2]output
	args := strings.Join(append(flags, fmt.Sprintf("-ctl 1=127.0.0.1:%d -group %d", base, ctlGroup)), " ")
	first := startNode(t, fmt.Sprintf("-node 2 %s -listen 127.0.0.1:%d -admin 127.0.0.1:%d -device %s -mount 1:%s", args, base+1, base+5, dev, mnts[0]), &outs[0])
	start(fmt.Sprintf("-node 3 %s -listen 127.0.0.1:%d -peers 2=127.0.0.1:%d -role client -mount 1:%s", args, base+3, base+1, mnts[1]), &outs[1])
	t.Cleanup(func() {
		for _, mnt := range mnts {
			if mounted(mnt) {
				if err := unix.Unmount(mnt, unix.MNT_DETACH); err != nil {
					t.Errorf("unmount %s: %v", mnt, err)
				}
			}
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
	if !within(60*time.Second, func() bool { return mounted(mnts[0]) && mounted(mnts[1]) }) {
		t.Fatalf("the nodes never mounted; they said:\n%s\n%s", outs[0].String(), outs[1].String())
	}
	return mnts, func() {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		nodes := fmt.Sprintf("%s,127.0.0.1:%d", pc.facts.ln.Addr(), base+5)
		for _, args := range [][]string{{"status"}, {"explain", "mount", "1"}, {"facts", "node-1"}, {"facts", "node-2"}} {
			var said bytes.Buffer
			_, code, err := dispatch(append(args, "-nodes", nodes, "-kubectl", "none"), strings.NewReader(""), &said, &said)
			t.Logf("$ rock-solid %s (exit %d, %v)\n%s", strings.Join(args, " "), code, err, said.String())
		}
		stacks := make([]byte, 4<<20)
		t.Logf("the test and the control plane:\n%s", stacks[:runtime.Stack(stacks, true)])
		_ = first.Process.Signal(unix.SIGQUIT)
		ended := make(chan struct{})
		go func() { _ = first.Wait(); close(ended) }()
		select {
		case <-ended:
		case <-time.After(20 * time.Second):
			t.Log("the first mount's daemon goes on 20 s after SIGQUIT")
		}
		for i := range outs {
			t.Logf("node %d said:\n%s", i+2, outs[i].String())
		}
	}
}

// On a control plane, a storage node and a client node, both mounting volume 1: what a program
// writes to a file after the kernel sent the file's last FLUSH is read by the next open on the
// other node, which had the file cached, and by a stat there, once the last RELEASE is served. A
// store to a mapping whose descriptor is closed comes so, at its munmap or its process's death,
// and a file opened, written and closed in an io_uring's own table, whose close sends no FLUSH.
// Needs root and RS_FUSE_DIR.
func TestWhatIsWrittenAfterAFilesLastFlushIsSeenOnTheOtherNodeOnceClosed(t *testing.T) {
	if path := os.Getenv("RS_DIRTY_MAPPING"); path != "" {
		m, err := mapped(path)
		if err != nil {
			t.Fatal(err)
		}
		copy(m, "stored")
		fmt.Println("dirty")
		time.Sleep(time.Minute)
		return
	}
	mnts := twoMounts(t)
	before := bytes.Repeat([]byte("before "), 4096/7)
	check := func(t *testing.T, name string, write func(t *testing.T, path string)) {
		a, b := filepath.Join(mnts[0], name), filepath.Join(mnts[1], name)
		if name == "unmounted" {
			a, b = b, a
		}
		if name != "ring" {
			if err := os.WriteFile(a, before, 0o644); err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(b); err != nil || !bytes.Equal(got, before) {
				t.Fatalf("the other node read %d bytes, %v", len(got), err)
			}
		}
		var was unix.Stat_t
		_ = unix.Stat(b, &was)
		write(t, a)
		var got []byte
		var is unix.Stat_t
		seen := func() bool {
			got, _ = os.ReadFile(b)
			return unix.Stat(b, &is) == nil && is.Mtim != was.Mtim && bytes.HasPrefix(got, []byte("stored"))
		}
		if !within(10*time.Second, seen) {
			t.Errorf("10 s after the close the other node reads %q, %d bytes, its mtime moved: %v", got[:min(len(got), 12)], len(got), is.Mtim != was.Mtim)
		}
	}
	t.Run("munmap", func(t *testing.T) {
		check(t, "munmap", func(t *testing.T, path string) {
			m, err := mapped(path)
			if err != nil {
				t.Fatal(err)
			}
			copy(m, "stored")
			if err := unix.Munmap(m); err != nil {
				t.Fatal(err)
			}
		})
	})
	t.Run("beside", func(t *testing.T) {
		check(t, "beside", func(t *testing.T, path string) {
			m, err := mapped(path)
			if err != nil {
				t.Fatal(err)
			}
			for _, flags := range []int{os.O_RDWR, os.O_RDONLY} {
				f, err := os.OpenFile(path, flags, 0)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = f.Close() })
			}
			copy(m, "stored")
			if err := unix.Munmap(m); err != nil {
				t.Fatal(err)
			}
		})
	})
	t.Run("killed", func(t *testing.T) {
		check(t, "killed", func(t *testing.T, path string) {
			c := exec.Command(os.Args[0], "-test.run", "^TestWhatIsWrittenAfterAFilesLastFlushIsSeenOnTheOtherNodeOnceClosed$")
			c.Env = append(os.Environ(), "RS_DIRTY_MAPPING="+path)
			out, err := c.StdoutPipe()
			if err != nil || c.Start() != nil {
				t.Fatal("the child did not start")
			}
			if n, err := out.Read(make([]byte, 6)); n == 0 {
				t.Fatal(err)
			}
			_ = c.Process.Kill()
			_ = c.Wait()
		})
	})
	t.Run("passed", func(t *testing.T) {
		check(t, "passed", func(t *testing.T, path string) {
			f, err := os.OpenFile(path, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			c := exec.Command("sh", "-c", "sleep 0.5; printf stored >&3")
			c.ExtraFiles = []*os.File{f}
			if err := c.Start(); err != nil {
				t.Fatal(err)
			}
			_ = f.Close()
			if err := c.Wait(); err != nil {
				t.Fatal(err)
			}
		})
	})
	inRing := func(flags uint32) func(t *testing.T, path string) {
		return func(t *testing.T, path string) {
			r := newRing(t)
			name, data := append([]byte(path), 0), []byte("stored in a ring")
			if e := r.do(18, 0, unix.AT_FDCWD, 0, unsafe.Pointer(&name[0]), 0o644, unix.O_RDWR|flags, 1); e < 0 {
				t.Fatalf("open: %v", unix.Errno(-e))
			}
			if n := r.do(23, 1, 0, 0, unsafe.Pointer(&data[0]), uint32(len(data)), 0, 0); n != int32(len(data)) {
				t.Fatalf("write: %d", n)
			}
			if e := r.do(19, 0, 0, 0, nil, 0, 0, 1); e < 0 {
				t.Fatalf("close: %v", unix.Errno(-e))
			}
		}
	}
	t.Run("ring", func(t *testing.T) { check(t, "ring", inRing(unix.O_CREAT)) })
	t.Run("ringinside", func(t *testing.T) { check(t, "ringinside", inRing(0)) })
	t.Run("unmounted", func(t *testing.T) {
		check(t, "unmounted", func(t *testing.T, path string) {
			inRing(0)(t, path)
			for err := unix.Unmount(mnts[1], 0); err != nil; err = unix.Unmount(mnts[1], 0) {
				if err != unix.EBUSY {
					t.Fatal(err)
				}
				time.Sleep(time.Millisecond)
			}
		})
	})
}
