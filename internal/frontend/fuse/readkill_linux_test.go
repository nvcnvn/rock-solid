package fuse

import (
	"encoding/binary"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/loop"
)

// attached is a daemon attached to dev as a node attaches one, its buffer from a fresh pool.
func attached(t *testing.T, dev Device) (*Daemon, []byte) {
	pool, err := loop.NewPool(1<<20, 16)
	if err != nil {
		t.Fatal(err)
	}
	d := New(Config{Volume: 1})
	if err := d.Attach(&core.Context{Pool: pool}, dev); err != nil {
		t.Fatal(err)
	}
	return d, pool.Bytes(d.buf)[:ReadBuffer]
}

// A page of the read buffer the process does not map makes the kernel fail the request it copies there
// with EIO when a SIGKILL is pending (fuse_dev_do_read), so an attached daemon has every page mapped, and
// locked where its limit lets it: MADV_PAGEOUT refuses a locked page with EINVAL.
func TestAnAttachedDaemonsReadBufferIsMapped(t *testing.T) {
	mapped := func(b []byte) {
		t.Helper()
		in := make([]byte, (len(b)+os.Getpagesize()-1)/os.Getpagesize())
		if _, _, e := unix.Syscall(unix.SYS_MINCORE, uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)), uintptr(unsafe.Pointer(&in[0]))); e != 0 {
			t.Fatal(e)
		}
		for i, r := range in {
			if r&1 == 0 {
				t.Fatalf("page %d of the read buffer's %d is not mapped", i, len(in))
			}
		}
	}
	var lim unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_MEMLOCK, &lim); err != nil {
		t.Fatal(err)
	}
	_, b := attached(t, Device{Fd: -1})
	mapped(b)
	if err := unix.Madvise(b, unix.MADV_PAGEOUT); err != unix.EINVAL && (os.Geteuid() == 0 || lim.Cur >= 1<<20) {
		t.Fatalf("the read buffer is not locked: %v", err)
	}
	if err := unix.Setrlimit(unix.RLIMIT_MEMLOCK, &unix.Rlimit{Max: lim.Max}); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Setrlimit(unix.RLIMIT_MEMLOCK, &lim) }()
	_, b = attached(t, Device{Fd: -1})
	mapped(b)
}

// TestReaderProcess is no test: it is the daemon TestAWriteReadByADyingDaemonIsNotFailed kills.
func TestReaderProcess(t *testing.T) {
	if os.Getenv("RS_READER") == "" {
		return
	}
	d, b := attached(t, Device{Fd: 3})
	if _, err := os.Stdout.WriteString("r"); err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := d.dev.Read(b); err != nil {
			t.Fatal(err)
		}
	}
}

// Through the kernel: a daemon killed at any moment around its read of a WRITE leaves that WRITE to its
// successor, and write(2) succeeds. Needs root and RS_FUSE_DIR.
func TestAWriteReadByADyingDaemonIsNotFailed(t *testing.T) {
	const rounds = 300
	dir := mountDir(t)
	dev, err := Mount(dir, 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := unix.Unmount(dir, unix.MNT_DETACH); err != nil {
			t.Errorf("unmount: %v", err)
		}
		_ = unix.Close(dev.Fd)
	})
	file := fuseproto.Attr{Ino: 2, Mode: unix.S_IFREG | 0o644, Nlink: 1, Size: fsclient.MaxWrite}
	buf := make([]byte, ReadBuffer)
	// serve answers the kernel's requests until done holds an error, and returns it.
	serve := func(done chan error) error {
		for end := time.Now().Add(20 * time.Second); time.Now().Before(end); {
			select {
			case err := <-done:
				return err
			default:
			}
			_, _ = unix.Poll([]unix.PollFd{{Fd: int32(dev.Fd), Events: unix.POLLIN}}, 1)
			n, err := dev.Read(buf)
			if err != nil {
				return err
			}
			var r fuseproto.Request
			if n == 0 {
				continue
			}
			_ = fuseproto.Decode(buf[:n], &r)
			reply := fuseproto.AppendError(nil, binary.LittleEndian.Uint64(buf[8:]), fuseproto.ENOSYS)
			switch r.Opcode {
			case fuseproto.OpInit:
				o, err := fsclient.Negotiate(&r.Init)
				if err != nil {
					return err
				}
				reply = fuseproto.AppendInit(nil, r.Unique, &o)
			case fuseproto.OpLookup:
				reply = fuseproto.AppendEntry(nil, r.Unique, &fuseproto.Entry{NodeID: 2, EntryValid: 3600, AttrValid: 3600, Attr: file})
			case fuseproto.OpGetattr:
				a := file
				if r.NodeID == 1 {
					a = fuseproto.Attr{Ino: 1, Mode: unix.S_IFDIR | 0o755, Nlink: 2}
				}
				reply = fuseproto.AppendAttr(nil, r.Unique, 3600, 0, &a)
			case fuseproto.OpWrite:
				reply = fuseproto.AppendWrite(nil, r.Unique, r.Size)
			case fuseproto.OpForget, fuseproto.OpBatchForget:
				continue
			}
			if err := dev.Write(reply); err != nil {
				return err
			}
		}
		t.Fatal("a call never returned")
		return nil
	}
	data := make([]byte, fsclient.MaxWrite)
	var f *os.File
	write := func(done chan error) {
		_, err := unix.Pwrite(int(f.Fd()), data, 0)
		done <- err
	}
	done := make(chan error, 1)
	go func() {
		var err error
		if f, err = os.OpenFile(filepath.Join(dir, "f"), os.O_WRONLY, 0); err == nil {
			_, err = unix.Pwrite(int(f.Fd()), data, 0)
		}
		// The kernel learns that no FLUSH is served: a child's exec closes f, and would wait for one's answer.
		if g, e := os.Open(filepath.Join(dir, "f")); e == nil {
			_ = g.Close()
		}
		done <- err
	}()
	if err := serve(done); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		go func() { done <- f.Close() }()
		_ = serve(done)
	})
	var failed, resent int
	for range rounds {
		c := exec.Command("/proc/self/exe", "-test.run=^TestReaderProcess$")
		c.Env = append(os.Environ(), "RS_READER=1")
		c.ExtraFiles = []*os.File{os.NewFile(uintptr(must(t, func() (int, error) { return unix.Dup(dev.Fd) })), "fuse")}
		out, err := c.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		if _, err := out.Read(make([]byte, 1)); err != nil {
			t.Fatal(err)
		}
		go write(done)
		for end := time.Now().Add(time.Duration(rand.IntN(400)) * time.Microsecond); time.Now().Before(end); {
		}
		_ = c.Process.Kill()
		_ = c.Wait()
		_ = c.ExtraFiles[0].Close()
		if err := dev.Write(fuseproto.AppendResend(nil)); err != nil {
			t.Fatal(err)
		}
		switch err := serve(done); err {
		case nil:
			resent++
		case unix.EIO:
			failed++
		default:
			t.Fatal(err)
		}
	}
	if failed > 0 {
		t.Fatalf("%d of %d writes failed with EIO, their daemon killed as it read them", failed, rounds)
	}
}

func must(t *testing.T, f func() (int, error)) int {
	n, err := f()
	if err != nil {
		t.Fatal(err)
	}
	return n
}
