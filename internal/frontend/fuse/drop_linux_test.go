package fuse

import (
	"bytes"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
)

// oneFile serves a mount of one file, "f" of node 2, whose first 8 bytes and mtime are v, with attributes and
// pages the kernel may keep.
type oneFile struct {
	dir string
	dev Device
	v   atomic.Uint64
	// hold keeps the READs unanswered, on held.
	hold  atomic.Bool
	held  chan uint64
	reads atomic.Uint64
	// drops answers an OPEN without keep_cache, and seen counts the OPENs and the FLUSHes and RELEASEs of a handle.
	drops                    atomic.Bool
	opens, flushes, releases atomic.Uint64
	// size is the file's, and holdAttr keeps the GETATTRs of it unanswered, on held; wrote takes each WRITE's data.
	size     atomic.Uint64
	holdAttr atomic.Bool
	// discards has the kernel discard the answer to each GETATTR.
	discards atomic.Bool
	attrs    atomic.Uint64
	// asker is the PID of the thread that named itself (fuseproto.GrantXattr), refused with noPID, and asked counts its GETATTRs of the file.
	asker atomic.Uint32
	noPID atomic.Bool
	asked atomic.Uint64
	// slowName answers each GETXATTR late.
	slowName atomic.Bool
	wrote    chan []byte
}

// fileGen is the generation of oneFile's file, without which no handle opens it.
const fileGen = 7

func newOneFile(t *testing.T) *oneFile {
	dir := mountDir(t)
	dev, err := Mount(dir, 1)
	if err != nil {
		t.Fatal(err)
	}
	f := &oneFile{dir: dir, dev: dev, held: make(chan uint64, 16), wrote: make(chan []byte, 16)}
	f.size.Store(4096)
	go f.serve()
	t.Cleanup(func() {
		if err := unix.Unmount(dir, unix.MNT_DETACH); err != nil {
			t.Errorf("unmount: %v", err)
		}
	})
	return f
}

func (f *oneFile) data() []byte {
	b := make([]byte, 4096)
	binary.LittleEndian.PutUint64(b, f.v.Load())
	return b
}

func (f *oneFile) serve() {
	buf := make([]byte, ReadBuffer)
	for {
		_, _ = unix.Poll([]unix.PollFd{{Fd: int32(f.dev.Fd), Events: unix.POLLIN}}, 100)
		n, err := f.dev.Read(buf)
		if err != nil {
			return
		}
		if n == 0 {
			continue
		}
		var r fuseproto.Request
		_ = fuseproto.Decode(buf[:n], &r)
		a := fuseproto.Attr{Ino: 2, Mode: unix.S_IFREG | 0o644, Nlink: 1, Size: f.size.Load(), Mtime: f.v.Load()}
		reply := fuseproto.AppendError(nil, binary.LittleEndian.Uint64(buf[8:]), fuseproto.ENOSYS)
		switch r.Opcode {
		case fuseproto.OpInit:
			o, err := fsclient.Negotiate(&r.Init)
			if err != nil {
				return
			}
			reply = fuseproto.AppendInit(nil, r.Unique, &o)
		case fuseproto.OpLookup:
			reply = fuseproto.AppendEntry(nil, r.Unique, &fuseproto.Entry{NodeID: 2, Generation: fileGen, EntryValid: 3600, AttrValid: 3600, Attr: a})
		case fuseproto.OpGetxattr:
			if ino, _, ok := fuseproto.GrantOf(r.Name); !ok || ino != 2 || r.NodeID != 1 || f.noPID.Load() {
				reply = fuseproto.AppendError(nil, r.Unique, fsclient.EOPNOTSUPP)
				break
			}
			if f.slowName.Load() {
				time.Sleep(50 * time.Millisecond)
			}
			f.asker.Store(r.PID)
			reply = fuseproto.AppendError(nil, r.Unique, fsclient.ENODATA)
		case fuseproto.OpGetattr:
			if r.NodeID == 2 && r.PID != 0 && r.PID == f.asker.Load() {
				f.asked.Add(1)
			}
			if r.NodeID == 1 {
				a = fuseproto.Attr{Ino: 1, Mode: unix.S_IFDIR | 0o755, Nlink: 2}
			} else if f.attrs.Add(1); f.holdAttr.Load() {
				f.held <- r.Unique
				continue
			} else if f.discards.Load() {
				_ = f.dev.Write(fuseproto.AppendInvalInode(nil, 2, -1, 0))
			}
			reply = fuseproto.AppendAttr(nil, r.Unique, 3600, 0, &a)
		case fuseproto.OpOpen:
			f.opens.Add(1)
			o := fuseproto.Open{Fh: 1, Flags: fuseproto.OpenKeepCache}
			if f.drops.Load() {
				o.Flags = 0
			}
			reply = fuseproto.AppendOpen(nil, r.Unique, o)
		case fuseproto.OpFlush:
			f.flushes.Add(1)
			reply = fuseproto.AppendEmpty(nil, r.Unique)
		case fuseproto.OpRelease:
			f.releases.Add(1)
			reply = fuseproto.AppendEmpty(nil, r.Unique)
		case fuseproto.OpOpendir:
			reply = fuseproto.AppendOpen(nil, r.Unique, fuseproto.Open{Fh: 2})
		case fuseproto.OpReleasedir:
			reply = fuseproto.AppendEmpty(nil, r.Unique)
		case fuseproto.OpWrite:
			f.wrote <- bytes.Clone(r.Data)
			reply = fuseproto.AppendWrite(nil, r.Unique, r.Size)
		case fuseproto.OpRead:
			f.reads.Add(1)
			if f.hold.Load() {
				f.held <- r.Unique
				continue
			}
			reply = fuseproto.AppendData(nil, r.Unique, f.data())
		case fuseproto.OpForget, fuseproto.OpBatchForget:
			continue
		}
		if f.dev.Write(reply) != nil {
			return
		}
	}
}

func (f *oneFile) open(t *testing.T) int {
	fd, err := unix.Open(filepath.Join(f.dir, "f"), unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	return fd
}

func readV(fd int) uint64 {
	b := make([]byte, 8)
	if n, err := unix.Pread(fd, b, 0); n != 8 || err != nil {
		return ^uint64(0)
	}
	return binary.LittleEndian.Uint64(b)
}

// oldReads changes the file in each round, makes the notification of drop, has 3 threads read it at once
// and counts the reads that returned a value from before the round.
func (f *oneFile) oldReads(t *testing.T, rounds int, drop []byte) (old int64) {
	fd := f.open(t)
	var n atomic.Int64
	for range rounds {
		_ = readV(fd)
		want := f.v.Add(1)
		if err := f.dev.Write(drop); err != nil {
			t.Fatal(err)
		}
		var ready atomic.Int32
		var wg sync.WaitGroup
		for range 3 {
			wg.Go(func() {
				runtime.LockOSThread()
				defer runtime.UnlockOSThread()
				for ready.Add(1); ready.Load() < 3; {
				}
				if readV(fd) != want {
					n.Add(1)
				}
			})
		}
		wg.Wait()
	}
	return n.Load()
}

// The kernel's gap a lock's grant is built for (issue #676): with its attributes of a file dropped alone,
// threads that read at once get old bytes, as an answer's mtime is stored before the pages are dropped.
// With the pages dropped too, and that waited for, none does. A kernel that shows none the first way has
// the gap closed: docs/tech-debts.md names what may go then. Needs root and RS_FUSE_DIR.
func TestAKernelPageDropLeavesNoOldBytesToReadersAtOnce(t *testing.T) {
	f := newOneFile(t)
	t.Logf("attributes dropped alone: %d of 6000 reads old", f.oldReads(t, 2000, fuseproto.AppendInvalInode(nil, 2, -1, 0)))
	if n := f.oldReads(t, 2000, fsclient.Drop{Ino: 2}.AppendDrop(nil)); n != 0 {
		t.Errorf("pages dropped: %d of 6000 reads old", n)
	}
}

// heldAt is the socket of a new holder that holds dev under key, the mount's path.
func heldAt(t *testing.T, dev Device, key string) string {
	sock := filepath.Join(t.TempDir(), "holder.sock")
	l, err := Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() { _ = NewHolder().Serve(l) }()
	if err := Hold(sock, key, []int{dev.Fd}); err != nil {
		t.Fatal(err)
	}
	return sock
}

func dropperOf(t *testing.T, dev Device, sock, key string) *Dropper {
	d := NewDropper(sock, key)
	if err := d.Attach(dev); err != nil {
		t.Fatal(err)
	}
	return d
}

// TestDropperProcess is no test: it is the daemon TestADaemonKilledDuringADropExits kills.
func TestDropperProcess(t *testing.T) {
	if os.Getenv("RS_DROPPER") == "" {
		return
	}
	d := NewDropper(os.Getenv("RS_DROPPER"), os.Getenv("RS_KEY"))
	d.Held.Store(os.Getenv("RS_HELD") != "")
	if err := d.Attach(Device{Fd: 3}); err != nil {
		t.Fatal(err)
	}
	d.Drop(fsclient.Drop{Ino: 2, Gen: fileGen}, func(error) {}, func(fsclient.DropEnd) { _, _ = os.Stdout.WriteString("done") })
	if _, err := os.Stdout.WriteString("r"); err != nil {
		t.Fatal(err)
	}
	select {}
}

// A daemon killed while the kernel waits, for a drop of a file's pages, on one that a READ in hand holds
// locked, exits at once when the holder makes the drop, so that its successor starts and answers the
// READ, which ends the drop. A thread of the daemon's own holds its exit until then. Needs root and RS_FUSE_DIR.
func TestADaemonKilledDuringADropExits(t *testing.T) {
	for _, held := range []bool{true, false} {
		f := newOneFile(t)
		fd := f.open(t)
		sock := heldAt(t, f.dev, f.dir)
		f.hold.Store(true)
		read := make(chan uint64, 1)
		go func() { read <- readV(fd) }()
		unique := <-f.held

		c := exec.Command("/proc/self/exe", "-test.run=^TestDropperProcess$")
		c.Env = append(os.Environ(), "RS_DROPPER="+sock, "RS_KEY="+f.dir)
		if held {
			c.Env = append(c.Env, "RS_HELD=1")
		}
		dup := os.NewFile(uintptr(must(t, func() (int, error) { return unix.Dup(f.dev.Fd) })), "fuse")
		c.ExtraFiles = []*os.File{dup}
		out, err := c.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		b := make([]byte, 8)
		if n, err := out.Read(b); n != 1 || err != nil {
			t.Fatalf("the daemon said %q, %v before the READ was answered", b[:n], err)
		}
		time.Sleep(200 * time.Millisecond)
		_ = c.Process.Kill()
		exited := make(chan struct{})
		go func() { _ = c.Wait(); close(exited) }()
		answered := false
		select {
		case <-exited:
		case <-time.After(3 * time.Second):
			answered = true
		}
		if held && answered {
			t.Error("the daemon killed while the holder made its drop did not exit")
		}
		if !held {
			t.Logf("with a thread of the daemon's own, it exits only once the READ is answered: %v", answered)
		}
		f.hold.Store(false)
		if err := f.dev.Write(fuseproto.AppendData(nil, unique, f.data())); err != nil {
			t.Fatal(err)
		}
		<-read
		<-exited
		_ = dup.Close()
	}
}

// A drop through the holder drops the file's pages, and one of a holder that knows no such request, or
// that holds nothing, is made all the same. Needs root and RS_FUSE_DIR.
func TestADropIsMadeWithTheHolderAndWithout(t *testing.T) {
	f := newOneFile(t)
	fd := f.open(t)
	sock := heldAt(t, f.dev, f.dir)
	for name, c := range map[string]struct {
		sock, key string
		held      bool
	}{"holder": {sock, f.dir, true}, "unknown key": {sock, "other", true}, "no socket": {sock + "x", f.dir, true}, "not held": {"", f.dir, false}} {
		d := dropperOf(t, f.dev, c.sock, c.key)
		d.Held.Store(c.held)
		_ = readV(fd)
		before := f.reads.Load()
		if _ = readV(fd); f.reads.Load() != before {
			t.Fatalf("%s: a read of a cached page asked the daemon", name)
		}
		done := make(chan struct{})
		d.Drop(fsclient.Drop{Ino: 2}, func(err error) { t.Errorf("%s: %v", name, err) }, func(fsclient.DropEnd) { close(done) })
		<-done
		if c.held && c.key == f.dir && c.sock == sock && len(d.idle) != 1 {
			t.Errorf("%s: the holder did not make the drop", name)
		}
		if _ = readV(fd); f.reads.Load() == before {
			t.Errorf("%s: the page was not dropped", name)
		}
	}
}
