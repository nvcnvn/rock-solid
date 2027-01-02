package fuse

import (
	"bytes"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
)

// kernelSize is the size the kernel holds of fd's file.
func kernelSize(t *testing.T, fd int) uint64 {
	t.Helper()
	var st unix.Statx_t
	if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH|unix.AT_STATX_DONT_SYNC, unix.STATX_SIZE, &st); err != nil {
		t.Fatal(err)
	}
	return st.Size
}

// endOf is how d's drop of the file ends.
func endOf(t *testing.T, d *Dropper, dr fsclient.Drop) fsclient.DropEnd {
	t.Helper()
	ends := make(chan fsclient.DropEnd, 1)
	d.Drop(dr, func(err error) { t.Errorf("the drop failed: %v", err) }, func(e fsclient.DropEnd) { ends <- e })
	select {
	case e := <-ends:
		return e
	case <-time.After(20 * time.Second):
		t.Fatal("the drop did not end in 20 s")
		return 0
	}
}

// olderHolder is the socket of a holder that holds dev under key and refuses what one from before opSize does.
func olderHolder(t *testing.T, dev Device, key string) string {
	sock := filepath.Join(t.TempDir(), "older.sock")
	l, err := Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	newer := heldAt(t, dev, key)
	go func() {
		for {
			c, err := l.AcceptUnix()
			if err != nil {
				return
			}
			go func(c *net.UnixConn) {
				defer c.Close()
				for b := make([]byte, 4096); ; {
					n, err := c.Read(b)
					if err != nil || n < 2 {
						return
					}
					answer := answerRefused
					if b[1] == opDrop {
						if _, _, err := ask(newer, opDrop, string(b[2:n]), nil); err == nil {
							answer = answerOK
						}
					}
					_, _ = c.Write([]byte{holderVersion, answer})
				}
			}(c)
		}
	}()
	return sock
}

// The holder has the kernel learn a file's stored size, one that went up or down, also from a daemon that answers later than the
// holder asks again for. Who can't ask says so, and why, and leaves the size as it is: without a holder, with an older one, and with one that
// does not see the mount. Needs root and RS_FUSE_DIR.
func TestADropBringsTheStoredSize(t *testing.T) {
	was := sizeWait
	t.Cleanup(func() { sizeWait = was })
	for _, c := range []struct {
		name, why string
		end       fsclient.DropEnd
		slow      bool
		sock      func(f *oneFile) (sock, key string)
	}{
		{"holder", "", fsclient.DropSized, false, func(f *oneFile) (string, string) { return heldAt(t, f.dev, f.dir), f.dir }},
		{"slow daemon", "", fsclient.DropSized, true, func(f *oneFile) (string, string) { return heldAt(t, f.dev, f.dir), f.dir }},
		{"every answer discarded", "", fsclient.DropUnsized, false, func(f *oneFile) (string, string) {
			sizeWait = 100 * time.Millisecond
			f.discards.Store(true)
			return heldAt(t, f.dev, f.dir), f.dir
		}},
		{"a thread the daemon cannot tell", "PID namespace", fsclient.DropUnsized, false, func(f *oneFile) (string, string) {
			f.noPID.Store(true)
			return heldAt(t, f.dev, f.dir), f.dir
		}},
		{"no holder", "no descriptor holder", fsclient.DropUnsized, false, func(f *oneFile) (string, string) { return "", f.dir }},
		{"older holder", "older release", fsclient.DropOld, false, func(f *oneFile) (string, string) { return olderHolder(t, f.dev, f.dir), f.dir }},
		{"mount out of view", "CAP_DAC_READ_SEARCH", fsclient.DropUnsized, false, func(f *oneFile) (string, string) {
			return heldAt(t, f.dev, f.dir+"-none"), f.dir + "-none"
		}},
		{"an empty directory in the mount's place", "CAP_DAC_READ_SEARCH", fsclient.DropUnsized, false, func(f *oneFile) (string, string) {
			dir := t.TempDir()
			return heldAt(t, f.dev, dir), dir
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newOneFile(t)
			fd := f.open(t)
			sizeWait = was
			sock, key := c.sock(f)
			d := dropperOf(t, f.dev, sock, key)
			d.Held.Store(sock != "")
			var said []string
			d.Says = func(why string) { said = append(said, why) }
			if c.slow {
				sizeWait = time.Millisecond
				f.holdAttr.Store(true)
				go func() {
					for u := range f.held {
						time.Sleep(200 * time.Millisecond)
						_ = f.dev.Write(fuseproto.AppendAttr(nil, u, 3600, 0, &fuseproto.Attr{Ino: 2, Mode: unix.S_IFREG | 0o644, Nlink: 1, Size: f.size.Load()}))
					}
				}()
			}
			for _, size := range []uint64{8192, 100} {
				old := kernelSize(t, fd)
				f.size.Store(size)
				want := old
				if c.end == fsclient.DropSized {
					want = size
				}
				if e := endOf(t, d, fsclient.Drop{Ino: 2, Gen: fileGen}); e != c.end {
					t.Errorf("the drop ended %d, not %d", e, c.end)
				}
				if got := kernelSize(t, fd); got != want {
					t.Errorf("the kernel's size is %d, not %d", got, want)
				}
			}
			if c.end == fsclient.DropSized && f.asked.Load() == 0 {
				t.Error("no GETATTR came under the PID the thread named itself by")
			}
			if c.why == "" && len(said) != 0 || c.why != "" && (len(said) != 1 || !strings.Contains(said[0], c.why)) {
				t.Errorf("said %q", said)
			}
		})
	}
}

// A daemon killed while its holder asks the kernel for a file's attributes, which it then never answers, exits at once, so that its
// successor starts and answers. Needs root and RS_FUSE_DIR.
func TestADaemonKilledDuringASizeRequestExits(t *testing.T) {
	f := newOneFile(t)
	_ = f.open(t)
	sock := heldAt(t, f.dev, f.dir)
	f.holdAttr.Store(true)
	c := exec.Command("/proc/self/exe", "-test.run=^TestDropperProcess$")
	c.Env = append(os.Environ(), "RS_DROPPER="+sock, "RS_KEY="+f.dir, "RS_HELD=1")
	dup := os.NewFile(uintptr(must(t, func() (int, error) { return unix.Dup(f.dev.Fd) })), "fuse")
	defer dup.Close()
	c.ExtraFiles = []*os.File{dup}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	unique := <-f.held
	_ = c.Process.Kill()
	exited := make(chan struct{})
	go func() { _ = c.Wait(); close(exited) }()
	select {
	case <-exited:
	case <-time.After(3 * time.Second):
		t.Error("the killed daemon did not exit")
	}
	f.holdAttr.Store(false)
	if err := f.dev.Write(fuseproto.AppendAttr(nil, unique, 3600, 0, &fuseproto.Attr{Ino: 2, Mode: unix.S_IFREG | 0o644, Nlink: 1, Size: 4096})); err != nil {
		t.Fatal(err)
	}
	<-exited
}

// TestHolderProcess is no test: it is the holder TestAHolderKilledDuringASizeRequestEndsTheDrop kills.
func TestHolderProcess(t *testing.T) {
	sock := os.Getenv("RS_HOLDER")
	if sock == "" {
		return
	}
	l, err := Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Fatal(NewHolder().Serve(l))
}

// A holder killed while it asks the kernel for a file's attributes ends the drop once the daemon answered them: the lock does not wait
// for the next holder. Needs root and RS_FUSE_DIR.
func TestAHolderKilledDuringASizeRequestEndsTheDrop(t *testing.T) {
	f := newOneFile(t)
	_ = f.open(t)
	sock := filepath.Join(t.TempDir(), "holder.sock")
	c := exec.Command("/proc/self/exe", "-test.run=^TestHolderProcess$")
	c.Env = append(os.Environ(), "RS_HOLDER="+sock)
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	for start := time.Now(); Hold(sock, f.dir, []int{f.dev.Fd}) != nil; time.Sleep(20 * time.Millisecond) {
		if time.Since(start) > 10*time.Second {
			t.Fatal("no holder in 10 s")
		}
	}
	d := dropperOf(t, f.dev, sock, f.dir)
	d.Held.Store(true)
	f.holdAttr.Store(true)
	go func() {
		unique := <-f.held
		_ = c.Process.Kill()
		f.holdAttr.Store(false)
		time.Sleep(100 * time.Millisecond)
		_ = f.dev.Write(fuseproto.AppendAttr(nil, unique, 3600, 0, &fuseproto.Attr{Ino: 2, Mode: unix.S_IFREG | 0o644, Nlink: 1, Size: 4096}))
	}()
	if e := endOf(t, d, fsclient.Drop{Ino: 2, Gen: fileGen}); e != fsclient.DropUnsized {
		t.Errorf("the drop ended %d, not %d", e, fsclient.DropUnsized)
	}
	_ = c.Wait()
}

// A process without the lock writes the page of the file's end through a mapping between the drops that raise the kernel's size. The
// kernel writes the page back whole, up to the raised size: every byte of another node's record in it as it is stored. Zeros for the last
// byte would be written over the record's end. Needs root and RS_FUSE_DIR.
func TestAPageMappedWhileTheSizeIsRaisedIsWrittenBackRight(t *testing.T) {
	f := newOneFile(t)
	f.size.Store(4) // The other node's record, whose last byte is not zero, then ends at 8.
	f.v.Store(0x0102030405060708)
	fd, err := unix.Open(filepath.Join(f.dir, "f"), unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	f.size.Store(8)
	want := f.data()[:8]
	dr := fsclient.Drop{Ino: 2, Gen: fileGen, Size: 8, Last: want[7]}
	if err := f.dev.Write(dr.AppendDrop(nil)); err != nil {
		t.Fatal(err)
	}
	mem, err := unix.Mmap(fd, 0, 4096, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Munmap(mem) }()
	mem[0] = 0x55
	if err := f.dev.Write(dr.AppendRaise(nil)); err != nil {
		t.Fatal(err)
	}
	if got := kernelSize(t, fd); got != 8 {
		t.Errorf("the kernel's size is %d once raised, not 8", got)
	}
	if err := f.dev.Write(dr.AppendDrop(nil)); err != nil {
		t.Fatal(err)
	}
	want[0] = 0x55
	select {
	case got := <-f.wrote:
		if !bytes.Equal(got, want) {
			t.Errorf("written back %x, not %x", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Error("the page was not written back")
	}
}

// The thread that named itself is the one that asks, also where others take its CPU while the daemon answers: a request under another PID
// waits for the very grant it is for. Needs root and RS_FUSE_DIR.
func TestTheThreadThatNamedItselfAsksForTheSize(t *testing.T) {
	f := newOneFile(t)
	_ = f.open(t)
	d := dropperOf(t, f.dev, heldAt(t, f.dev, f.dir), f.dir)
	d.Held.Store(true)
	f.slowName.Store(true)
	stop := make(chan struct{})
	defer close(stop)
	for range 2 * runtime.GOMAXPROCS(0) {
		go func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
			}
		}()
	}
	for n := uint64(1); n <= 20; n++ {
		if e := endOf(t, d, fsclient.Drop{Ino: 2, Gen: fileGen}); e != fsclient.DropSized || f.asked.Load() < n {
			t.Fatalf("drop %d ended %d, with %d requests from the thread named", n, e, f.asked.Load())
		}
	}
}

// A raise is a store between two drops: the first takes a page that may hold another node's old bytes, the second the one a process without
// the lock read in before the store.
func TestARaiseDropsThePagesBeforeAndAfterTheStore(t *testing.T) {
	dev, r := pipeDevice(t)
	defer unix.Close(dev.Fd)
	dr := fsclient.Drop{Ino: 2, Size: 8, Last: 1}
	if err := notify(dev, opRaise, dr); err != nil {
		t.Fatal(err)
	}
	if want := dr.AppendDrop(dr.AppendRaise(dr.AppendDrop(nil))); !bytes.Equal(written(t, r), want) {
		t.Error("the kernel is not told to drop the pages, store the byte and drop the pages again")
	}
}
