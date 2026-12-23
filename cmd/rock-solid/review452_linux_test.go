package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	rwfDsync, rwfSync, rwfAppend = 2, 4, 16
	ringWrite                    = 23
)

// killMount kills the daemon that serves mnt and waits for the kernel to end the mount's connection.
func killMount(t *testing.T, mnt string) {
	t.Helper()
	ps, _ := filepath.Glob("/proc/[0-9]*/environ")
	for _, p := range ps {
		if b, err := os.ReadFile(p); err == nil && bytes.Contains(b, []byte("-mount 1:"+mnt)) && bytes.Contains(b, []byte("RS_NODE_ARGS=")) {
			pid, _ := strconv.Atoi(strings.Split(p, "/")[2])
			if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			var st unix.Stat_t
			if !within(10*time.Second, func() bool { return unix.Lstat(filepath.Join(mnt, "x"), &st) == unix.ENOTCONN }) {
				t.Fatal("the killed daemon's mount still answers")
			}
			return
		}
	}
	t.Fatal("no daemon serves " + mnt)
}

// aioWrite is one write by libaio's calls.
func aioWrite(fd int, b []byte, off int64, rwf uint32) (int, error) {
	var ctx uintptr
	if _, _, e := unix.Syscall(unix.SYS_IO_SETUP, 1, uintptr(unsafe.Pointer(&ctx)), 0); e != 0 {
		return 0, e
	}
	defer func() { _, _, _ = unix.Syscall(unix.SYS_IO_DESTROY, ctx, 0, 0) }()
	cb := make([]byte, 64)
	e := binary.NativeEndian
	e.PutUint32(cb[12:], rwf)
	e.PutUint16(cb[16:], 1)
	e.PutUint32(cb[20:], uint32(fd))
	e.PutUint64(cb[24:], uint64(uintptr(unsafe.Pointer(&b[0]))))
	e.PutUint64(cb[32:], uint64(len(b)))
	e.PutUint64(cb[40:], uint64(off))
	p := unsafe.Pointer(&cb[0])
	if _, _, e := unix.Syscall(unix.SYS_IO_SUBMIT, ctx, 1, uintptr(unsafe.Pointer(&p))); e != 0 {
		return 0, e
	}
	ev := make([]int64, 4)
	if _, _, e := unix.Syscall6(unix.SYS_IO_GETEVENTS, ctx, 1, 1, uintptr(unsafe.Pointer(&ev[0])), 0, 0); e != 0 {
		return 0, e
	}
	if ev[2] < 0 {
		return 0, unix.Errno(-ev[2])
	}
	return int(ev[2]), nil
}

// deepRing is an io_uring of 64 entries that waits for each completion it names, where ring.do may return
// before one: a signal ends io_uring_enter's wait with the count it submitted.
type deepRing struct {
	fd                                int
	sqTail, sqArr, cqHead, cqTail, cq unsafe.Pointer
	sqe                               []byte
}

func newDeepRing(t testing.TB) *deepRing {
	t.Helper()
	p := make([]byte, 120)
	fd, _, e := unix.Syscall(unix.SYS_IO_URING_SETUP, 64, uintptr(unsafe.Pointer(&p[0])), 0)
	if e != 0 {
		t.Skip("io_uring_setup: ", e)
	}
	t.Cleanup(func() { _ = unix.Close(int(fd)) })
	at := func(i int) uint32 { return binary.NativeEndian.Uint32(p[i:]) }
	mem, err := unix.Mmap(int(fd), 0, 16384, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED|unix.MAP_POPULATE)
	if err != nil {
		t.Fatal(err)
	}
	sqe, err := unix.Mmap(int(fd), 0x10000000, 4096, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED|unix.MAP_POPULATE)
	if err != nil {
		t.Fatal(err)
	}
	r := &deepRing{int(fd), unsafe.Pointer(&mem[at(44)]), unsafe.Pointer(&mem[at(64)]), unsafe.Pointer(&mem[at(80)]), unsafe.Pointer(&mem[at(84)]), unsafe.Pointer(&mem[at(100)]), sqe}
	for i := range 64 {
		*(*uint32)(unsafe.Add(r.sqArr, 4*i)) = uint32(i)
	}
	return r
}

// put queues a write of b, tagged tag.
func (r *deepRing) put(fd int, b []byte, off int64, rwf uint32, tag uint64) {
	i := atomic.LoadUint32((*uint32)(r.sqTail))
	q, e := r.sqe[i%64*64:][:64], binary.NativeEndian
	clear(q)
	q[0] = ringWrite
	e.PutUint32(q[4:], uint32(fd))
	e.PutUint64(q[8:], uint64(off))
	e.PutUint64(q[16:], uint64(uintptr(unsafe.Pointer(&b[0]))))
	e.PutUint32(q[24:], uint32(len(b)))
	e.PutUint32(q[28:], rwf)
	e.PutUint64(q[32:], tag)
	atomic.AddUint32((*uint32)(r.sqTail), 1)
}

// next submits n queued writes and waits for one completion.
func (r *deepRing) next(n int) (tag uint64, res int32) {
	for {
		h := atomic.LoadUint32((*uint32)(r.cqHead))
		if n == 0 && h != atomic.LoadUint32((*uint32)(r.cqTail)) {
			c := unsafe.Add(r.cq, uintptr(h%128)*16)
			tag, res = *(*uint64)(c), *(*int32)(unsafe.Add(c, 8))
			atomic.StoreUint32((*uint32)(r.cqHead), h+1)
			return tag, res
		}
		k, _, _ := unix.Syscall6(unix.SYS_IO_URING_ENTER, uintptr(r.fd), uintptr(n), 1, 1, 0, 0)
		if int(k) > 0 {
			n -= min(n, int(k))
		}
	}
}

type syncCall struct {
	name        string
	flags, setf int
	off         int64 // past the end when at or over 32 KiB
	n           int
	loses       string
	do          func(fd int, b []byte, off int64) (int, error)
}

func syncCalls(t *testing.T, r *deepRing) []syncCall {
	p := func(fd int, b []byte, off int64) (int, error) { return unix.Pwrite(fd, b, off) }
	app := func(fd int, b []byte, _ int64) (int, error) { return unix.Write(fd, b) }
	v2 := func(f int) func(int, []byte, int64) (int, error) {
		return func(fd int, b []byte, off int64) (int, error) { return unix.Pwritev2(fd, [][]byte{b}, off, f) }
	}
	u := func(f uint32) func(int, []byte, int64) (int, error) {
		return func(fd int, b []byte, off int64) (int, error) {
			r.put(fd, b, off, f, 0)
			_, n := r.next(1)
			if n < 0 {
				return 0, unix.Errno(-n)
			}
			return int(n), nil
		}
	}
	a := func(f uint32) func(int, []byte, int64) (int, error) {
		return func(fd int, b []byte, off int64) (int, error) { return aioWrite(fd, b, off, f) }
	}
	v := func(fd int, b []byte, off int64) (int, error) {
		return unix.Pwritev(fd, [][]byte{b[:len(b)/2], b[len(b)/2:]}, off)
	}
	splice := func(fd int, b []byte, off int64) (int, error) {
		var ps [2]int
		if err := unix.Pipe(ps[:]); err != nil {
			return 0, err
		}
		defer func() { _ = unix.Close(ps[0]); _ = unix.Close(ps[1]) }()
		if _, err := unix.Write(ps[1], b); err != nil {
			return 0, err
		}
		n, err := unix.Splice(ps[0], nil, fd, &off, len(b), 0)
		return int(n), err
	}
	source := func(dir string, b []byte) (int, error) {
		f, err := os.CreateTemp(dir, "src")
		if err != nil {
			return 0, err
		}
		if _, err := f.Write(b); err != nil {
			return 0, err
		}
		if err := f.Sync(); err != nil {
			return 0, err
		}
		fd, err := unix.Dup(int(f.Fd()))
		_ = f.Close()
		return fd, err
	}
	sendfile := func(fd int, b []byte, off int64) (int, error) {
		src, err := source(t.TempDir(), b)
		if err != nil {
			return 0, err
		}
		defer func() { _ = unix.Close(src) }()
		if _, err := unix.Seek(fd, off, 0); err != nil {
			return 0, err
		}
		var from int64
		return unix.Sendfile(fd, src, &from, len(b))
	}
	copyRange := func(fd int, b []byte, off int64) (int, error) {
		path, err := os.Readlink(fmt.Sprint("/proc/self/fd/", fd))
		if err != nil {
			return 0, err
		}
		src, err := source(filepath.Dir(path), b)
		if err != nil {
			return 0, err
		}
		defer func() { _ = unix.Close(src) }()
		var from int64
		return unix.CopyFileRange(src, &from, fd, &off, len(b), 0)
	}
	const ds, sy, di, ap, past, big = unix.O_DSYNC, unix.O_SYNC, unix.O_DIRECT, unix.O_APPEND, 32 << 10, 1 << 20
	return []syncCall{
		{name: "control-plain", do: p, loses: "no sync flag"},
		{name: "control-uring-direct", flags: di, do: u(0), loses: "no sync flag"},
		{name: "pwrite-O_SYNC", flags: sy, do: p},
		{name: "pwrite-O_DSYNC", flags: ds, do: p},
		{name: "pwritev2-RWF_DSYNC", do: v2(rwfDsync)},
		{name: "pwritev2-RWF_SYNC", do: v2(rwfSync)},
		{name: "direct-pwrite-O_SYNC", flags: di | sy, do: p},
		{name: "direct-pwrite-O_DSYNC", flags: di | ds, do: p},
		{name: "direct-pwritev2-RWF_DSYNC", flags: di, do: v2(rwfDsync)},
		{name: "direct-pwritev2-RWF_SYNC", flags: di, do: v2(rwfSync)},
		{name: "uring-O_DSYNC", flags: ds, do: u(0)},
		{name: "uring-RWF_DSYNC", do: u(rwfDsync)},
		{name: "direct-uring-O_DSYNC", flags: di | ds, do: u(0)},
		{name: "direct-uring-O_SYNC", flags: di | sy, do: u(0)},
		{name: "direct-uring-RWF_DSYNC", flags: di, do: u(rwfDsync)},
		{name: "direct-uring-RWF_SYNC", flags: di, do: u(rwfSync)},
		{name: "direct-uring-O_DSYNC-past-end", flags: di | ds, off: past, do: u(0)},
		{name: "direct-uring-O_DSYNC-1MiB-past-end", flags: di | ds, off: past, n: big, do: u(0)},
		{name: "direct-uring-O_DSYNC-append", flags: di | ds | ap, off: past, do: u(0)},
		{name: "direct-uring-RWF_DSYNC-RWF_APPEND", flags: di, off: past, do: u(rwfDsync | rwfAppend)},
		{name: "aio-O_DSYNC", flags: ds, do: a(0)},
		{name: "direct-aio-O_DSYNC", flags: di | ds, do: a(0)},
		{name: "direct-aio-RWF_DSYNC", flags: di, do: a(rwfDsync)},
		{name: "direct-aio-RWF_SYNC", flags: di, do: a(rwfSync)},
		{name: "append-O_DSYNC", flags: ds | ap, off: past, do: app},
		{name: "direct-append-O_DSYNC", flags: di | ds | ap, off: past, do: app},
		{name: "past-end-O_DSYNC", flags: ds, off: past, do: p},
		{name: "past-a-gap-direct-O_DSYNC", flags: di | ds, off: 6 << 20, do: p},
		{name: "past-a-gap-direct-aio-O_DSYNC", flags: di | ds, off: 6 << 20, do: a(0)},
		{name: "1MiB-O_DSYNC", flags: ds, n: big, do: p},
		{name: "1MiB-direct-O_DSYNC", flags: di | ds, n: big, do: p},
		{name: "writev-O_DSYNC", flags: ds, do: v},
		{name: "direct-writev-O_DSYNC", flags: di | ds, n: 8192, do: v},
		{name: "splice-O_DSYNC", flags: ds, do: splice},
		{name: "direct-splice-O_DSYNC", flags: di | ds, do: splice},
		{name: "sendfile-O_DSYNC", flags: ds, do: sendfile},
		{name: "O_DIRECT-by-fcntl-uring-O_DSYNC", flags: ds, setf: di, do: u(0)},
		{name: "O_DSYNC-by-fcntl", setf: ds, do: p, loses: "Linux ignores O_DSYNC in F_SETFL"},
		{name: "copy_file_range-O_DSYNC", flags: ds, do: copyRange, loses: "documented"},
	}
}

// Every call that writes synced, one file each, on a mount whose daemon is killed right after the
// last answer: the other node, which had cached each file, reads each call's bytes. The plain writes
// among them come first and are lost, so the kill came before any flush of its own.
func TestReview452ASyncedWriteSurvivesItsDaemonsKill(t *testing.T) {
	mnts := twoMounts(t)
	r := newDeepRing(t)
	calls := syncCalls(t, r)
	fds, data := make([]int, len(calls)), make([][]byte, len(calls))
	for i, c := range calls {
		if calls[i].n == 0 {
			calls[i].n = 4096
		}
		size := 32 << 10
		if c.n > size && c.off == 0 {
			size = c.n
		}
		path := filepath.Join(mnts[1], c.name)
		if err := os.WriteFile(path, aligned(1, size), 0o644); err != nil {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(filepath.Join(mnts[0], c.name)); err != nil || len(b) != size {
			t.Fatal(len(b), err)
		}
		var err error
		if fds[i], err = unix.Open(path, unix.O_RDWR|c.flags, 0); err != nil {
			t.Fatal(c.name, err)
		}
		if c.setf != 0 {
			if _, err := unix.FcntlInt(uintptr(fds[i]), unix.F_SETFL, c.flags|c.setf); err != nil {
				t.Fatal(c.name, err)
			}
		}
		data[i] = aligned(uint64(i+2), calls[i].n)
		var st unix.Stat_t
		_ = unix.Fstat(fds[i], &st)
		t.Logf("CASE %d %s", st.Ino, c.name)
	}
	mark := func(s string) {
		if p := os.Getenv("RS_REQLOG"); p != "" {
			f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
			if err == nil {
				_, _ = f.WriteString(s + "\n")
				_ = f.Close()
			}
		}
	}
	// Once the node has a grant of space, its plain writes stay in its buffer.
	if err := os.WriteFile(filepath.Join(mnts[1], "warm"), aligned(1, 16<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
	mark("START")
	start := time.Now()
	for i, c := range calls {
		if n, err := c.do(fds[i], data[i], c.off); n != c.n || err != nil {
			t.Errorf("%s: wrote %d of %d, %v", c.name, n, c.n, err)
		}
	}
	mark("KILL")
	took := time.Since(start)
	killMount(t, mnts[1])
	t.Logf("%d calls in %v, then killed", len(calls), took)
	for i, c := range calls {
		_ = unix.Close(fds[i])
		b, err := os.ReadFile(filepath.Join(mnts[0], c.name))
		kept := err == nil && len(b) >= int(c.off)+c.n && bytes.Equal(b[c.off:int(c.off)+c.n], data[i])
		t.Logf("RESULT %-40s kept=%t size=%d %v", c.name, kept, len(b), err)
		if kept == (c.loses != "") {
			t.Errorf("%s: kept %t, though %q", c.name, kept, c.loses)
		}
	}
}

// A 2 MiB call through O_DIRECT|O_DSYNC past the end of a file on a volume with 1 MiB of room: what each
// way to make it returns, what is left on both nodes, and what the fsync after it says. RS_PLAIN_DIR runs
// the same on another file system, made full by its own size.
func TestReview452ASyncedCallOnAFullVolume(t *testing.T) {
	const page, volume = 4096, 1 << 30
	var dirs [2]string
	if d := os.Getenv("RS_PLAIN_DIR"); d != "" {
		dirs = [2]string{d, d}
	} else {
		dirs = twoMounts(t)
	}
	r := newDeepRing(t)
	fill, err := os.Create(filepath.Join(dirs[0], "fill"))
	if err != nil {
		t.Fatal(err)
	}
	var fs unix.Statfs_t
	if err := unix.Statfs(dirs[0], &fs); err != nil {
		t.Fatal(err)
	}
	calls := map[string]func(fd int, b []byte, off int64) (int, error){
		"pwrite": func(fd int, b []byte, off int64) (int, error) { return unix.Pwrite(fd, b, off) },
		"aio":    func(fd int, b []byte, off int64) (int, error) { return aioWrite(fd, b, off, 0) },
		"uring": func(fd int, b []byte, off int64) (int, error) {
			r.put(fd, b, off, 0, 0)
			if _, n := r.next(1); n < 0 {
				return 0, unix.Errno(-n)
			} else {
				return int(n), nil
			}
		},
	}
	names := []string{"pwrite", "aio", "uring"}
	open := func(name string, dir int) int {
		fd, err := unix.Open(filepath.Join(dirs[dir], name), unix.O_RDWR|unix.O_CREAT|unix.O_DIRECT|unix.O_DSYNC, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = unix.Close(fd) })
		return fd
	}
	fds := map[string]int{}
	for _, name := range names {
		fds[name] = open(name, 0)
		if n, err := unix.Pwrite(fds[name], aligned(1, page), 0); n != page || err != nil {
			t.Fatal(n, err)
		}
	}
	room := int64(volume - 1<<20)
	if dirs[0] == dirs[1] {
		room = int64(fs.Bavail) * fs.Bsize
	}
	if err := unix.Fallocate(int(fill.Fd()), 0, 0, room); err != nil {
		t.Fatal(err)
	}
	if dirs[0] == dirs[1] {
		// Root may write what is reserved to it: take that too, but for a MiB.
		if err := unix.Statfs(dirs[0], &fs); err != nil {
			t.Fatal(err)
		}
		for left := int64(fs.Bfree)*fs.Bsize - 1<<20; left > 0; left -= 256 << 10 {
			if err := unix.Fallocate(int(fill.Fd()), 0, room, 256<<10); err != nil {
				break
			}
			room += 256 << 10
		}
	}
	for _, name := range names {
		fd := fds[name]
		data := aligned(7, 2<<20)
		n, err := calls[name](fd, data, page)
		var here, there unix.Stat_t
		_ = unix.Fstat(fd, &here)
		sync := unix.Fsync(fd)
		again := unix.Fsync(fd)
		_ = unix.Stat(filepath.Join(dirs[1], name), &there)
		b, _ := os.ReadFile(filepath.Join(dirs[1], name))
		first := len(b) >= page && bytes.Equal(b[:page], aligned(1, page))
		good := 0
		for good < len(b)-page && good < len(data) && b[page+good] == data[good] {
			good++
		}
		small, serr := calls[name](fd, aligned(8, page), 0)
		t.Logf("%-6s 2 MiB: %d, %v; size here %d, there %d; first page kept %t, %d of the %d bytes past it are the call's; fsync %v, %v; a page inside the file then %d, %v",
			name, n, err, here.Size, there.Size, first, good, len(b)-page, sync, again, small, serr)
		if err == nil || !first {
			t.Errorf("%s: a call that did not fit answered %d, %v", name, n, err)
		}
		_ = unix.Unlink(filepath.Join(dirs[0], name))
	}
}

// Overwrites of random pages of a file by an io_uring at several depths, with O_DSYNC and without.
func TestReview452Rate(t *testing.T) {
	if os.Getenv("RS_RATE") == "" {
		t.Skip("RS_RATE")
	}
	const size = 16 << 20
	mnts := twoMounts(t)
	r := newDeepRing(t)
	path := filepath.Join(mnts[0], "rate")
	if err := os.WriteFile(path, aligned(1, size), 0o644); err != nil {
		t.Fatal(err)
	}
	b := aligned(2, 4096)
	for round := range 2 {
		for _, flags := range []int{unix.O_DSYNC, 0} {
			fd, err := unix.Open(path, unix.O_RDWR|unix.O_DIRECT|flags, 0)
			if err != nil {
				t.Fatal(err)
			}
			for _, depth := range []int{1, 4, 16, 32} {
				at, ops := uint32(1), 0
				put := func() {
					at = at*1664525 + 1013904223
					r.put(fd, b, int64(at>>8%(size/4096))*4096, 0, 0)
				}
				for range depth {
					put()
				}
				start, queued := time.Now(), depth
				for time.Since(start) < 1500*time.Millisecond {
					if _, n := r.next(queued); n != 4096 {
						t.Fatal(n)
					}
					ops++
					put()
					queued = 1
				}
				rate := float64(ops) / time.Since(start).Seconds()
				r.next(1)
				for range depth - 1 {
					r.next(0)
				}
				t.Logf("RATE round %d dsync=%t depth=%d %.0f/s", round, flags != 0, depth, rate)
			}
			_ = unix.Close(fd)
		}
	}
}

// A ring keeps 16 synced writes in flight over two files, some past the end, while plain writes fill other
// pages of the same files; the daemon is killed under them. The other node reads every page a completed
// write was the last to write, or a later one still in flight.
func TestReview452AcknowledgedWritesSurviveAKillUnderLoad(t *testing.T) {
	const page, pages, files = 4096, 2048, 2
	mnts := twoMounts(t)
	r := newDeepRing(t)
	var fd, plain [files]int
	name := func(m, f int) string { return filepath.Join(mnts[m], fmt.Sprint("load", f)) }
	for f := range files {
		// One file starts empty, so its writes extend it.
		if err := os.WriteFile(name(1, f), aligned(1, f*pages*page), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := os.ReadFile(name(0, f)); err != nil {
			t.Fatal(err)
		}
		var err error
		if fd[f], err = unix.Open(name(1, f), unix.O_RDWR|unix.O_DIRECT|unix.O_DSYNC, 0); err != nil {
			t.Fatal(err)
		}
		if plain[f], err = unix.Open(name(1, f), unix.O_RDWR, 0); err != nil {
			t.Fatal(err)
		}
	}
	type write struct {
		f, p int
		b    []byte
	}
	acked, sent := map[[2]int]uint64{}, map[[2]int]uint64{}
	inFlight := map[uint64]write{}
	id, at := uint64(1), uint32(time.Now().UnixNano())
	put := func() {
		for {
			at = at*1664525 + 1013904223
			w := write{f: int(at >> 8 % files), p: int(at>>10%(pages/2)) * 2}
			k := [2]int{w.f, w.p}
			if sent[k] != acked[k] {
				continue
			}
			id++
			w.b = aligned(id, page)
			sent[k], inFlight[id] = id, w
			r.put(fd[w.f], w.b, int64(w.p)*page, 0, id)
			return
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		b := aligned(3, page)
		for i := 0; ; i++ {
			if _, err := unix.Pwrite(plain[i%files], b, int64(i*7%(pages/2)*2+1)*page); err != nil {
				return
			}
			time.Sleep(200 * time.Microsecond)
		}
	}()
	killed := make(chan struct{})
	go func() {
		time.Sleep(3 * time.Second)
		killMount(t, mnts[1])
		close(killed)
	}()
	for range 16 {
		put()
	}
	n, queued := 0, 16
	for len(inFlight) > 0 {
		tag, res := r.next(queued)
		queued = 0
		w := inFlight[tag]
		delete(inFlight, tag)
		if res == page {
			acked[[2]int{w.f, w.p}] = tag
			n++
			put()
			queued = 1
		}
	}
	<-killed
	<-done
	bad := 0
	for f := range files {
		b, err := os.ReadFile(name(0, f))
		if err != nil {
			t.Fatal(err)
		}
		for k, a := range acked {
			if k[0] != f || a == 0 {
				continue
			}
			got := uint64(0)
			if off := k[1] * page; off+page <= len(b) {
				got = binary.NativeEndian.Uint64(b[off:]) >> 32
				if !bytes.Equal(b[off:off+page], aligned(got, page)) {
					got = 0
				}
			}
			if got != a && got != sent[k] {
				bad++
				if bad < 5 {
					t.Errorf("file %d page %d: write %d was answered, %d in flight, the other node reads %d", f, k[1], a, sent[k], got)
				}
			}
		}
	}
	t.Logf("%d synced writes answered on %d pages before the kill, %d lost", n, len(acked), bad)
}
