// Command sizerule serves one file, f, over /dev/fuse, and says what the kernel asks of it once the daemon lost the
// file's second page: the size rule of docs/design/lost-writes.md, tried on a real mount. Run it as root.
package main

import (
	"encoding/binary"
	"fmt"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const page = 4096

var (
	mu    sync.Mutex
	size  = uint64(page)
	lost  bool // a GETATTR that names a handle and a READ fail EIO; attributes come with a timeout of 0
	log   []string
	valid = uint64(1)
)

func note(f string, a ...any) { log = append(log, fmt.Sprintf(f, a...)) }

func attr(b []byte, root bool) []byte {
	w := binary.LittleEndian
	ino, sz, mode := uint64(2), size, uint32(syscall.S_IFREG|0o666)
	if root {
		ino, sz, mode = 1, 0, syscall.S_IFDIR|0o755
	}
	b = w.AppendUint64(b, ino)
	b = w.AppendUint64(b, sz)
	b = w.AppendUint64(b, (sz+511)/512)
	b = append(b, make([]byte, 24+12)...) // times
	b = w.AppendUint32(b, mode)
	b = w.AppendUint32(b, 1)
	b = append(b, make([]byte, 12)...) // uid, gid, rdev
	b = w.AppendUint32(b, page)
	return w.AppendUint32(b, 0)
}

func serve(fd int) {
	w := binary.LittleEndian
	buf := make([]byte, 1<<20)
	for {
		n, err := syscall.Read(fd, buf)
		if err == syscall.EINTR || err == syscall.ENOENT {
			continue
		} else if err != nil {
			return
		}
		op, uniq, node, in := w.Uint32(buf[4:]), w.Uint64(buf[8:]), w.Uint64(buf[16:]), buf[40:n]
		var out []byte
		var errno int32
		mu.Lock()
		ttl := valid
		if lost {
			ttl = 0
		}
		switch op {
		case 26: // INIT: FUSE_ASYNC_READ, FUSE_BIG_WRITES, FUSE_AUTO_INVAL_DATA
			out = make([]byte, 64)
			w.PutUint32(out, 7)
			w.PutUint32(out[4:], 38)
			w.PutUint32(out[8:], 1<<17)
			w.PutUint32(out[12:], 1|1<<5|1<<12)
			w.PutUint32(out[20:], 1<<17)
			w.PutUint32(out[24:], 1)
		case 1: // LOOKUP
			note("LOOKUP")
			out = w.AppendUint64(nil, 2)
			out = append(out, make([]byte, 8)...)
			out = w.AppendUint64(out, 0)
			out = w.AppendUint64(out, ttl)
			out = append(out, make([]byte, 8)...)
			out = attr(out, false)
		case 3: // GETATTR
			fh := w.Uint32(in)&1 != 0
			if node == 2 {
				note("GETATTR handle=%v", fh)
			}
			if node == 2 && fh && lost {
				errno = -int32(syscall.EIO)
				break
			}
			out = append(w.AppendUint64(nil, ttl), make([]byte, 8)...)
			out = attr(out, node == 1)
		case 14, 27: // OPEN, OPENDIR
			out = make([]byte, 16)
			out[0] = 7
		case 15: // READ
			off, sz := w.Uint64(in[8:]), uint64(w.Uint32(in[16:]))
			note("READ %d+%d", off, sz)
			if lost {
				errno = -int32(syscall.EIO)
				break
			}
			if off < size {
				out = []byte(strings.Repeat("x", int(min(sz, size-off))))
			}
		case 16: // WRITE
			off, sz := w.Uint64(in[8:]), w.Uint32(in[16:])
			note("WRITE %d+%d", off, sz)
			size = max(size, off+uint64(sz))
			out = w.AppendUint32(nil, sz)
			out = w.AppendUint32(out, 0)
		case 2, 42: // FORGET, BATCH_FORGET
			mu.Unlock()
			continue
		case 18, 25, 29, 20: // RELEASE, FLUSH, RELEASEDIR, FSYNC
		default:
			errno = -int32(syscall.ENOSYS)
		}
		mu.Unlock()
		r := w.AppendUint32(nil, uint32(16+len(out)))
		r = w.AppendUint32(r, uint32(errno))
		r = w.AppendUint64(r, uniq)
		_, _ = syscall.Write(fd, append(r, out...))
	}
}

func step(what string, f func() string) {
	mu.Lock()
	log = nil
	mu.Unlock()
	res := f()
	mu.Lock()
	fmt.Printf("%-62s %-22s %s\n", what, res, strings.Join(log, ", "))
	mu.Unlock()
}

func res(n int64, err error) string {
	if err != nil {
		return err.(syscall.Errno).Error()
	}
	return fmt.Sprint(n)
}

func main() {
	dir, _ := os.MkdirTemp("", "sizerule")
	fd, err := syscall.Open("/dev/fuse", syscall.O_RDWR|syscall.O_CLOEXEC, 0)
	if err == nil {
		err = syscall.Mount("sizerule", dir, "fuse", syscall.MS_NOSUID|syscall.MS_NODEV, fmt.Sprintf("fd=%d,rootmode=40000,user_id=0,group_id=0,default_permissions,allow_other", fd))
	}
	if err != nil {
		fmt.Println("mount:", err)
		os.Exit(1)
	}
	defer func() { _ = syscall.Unmount(dir, syscall.MNT_DETACH); _ = os.Remove(dir) }()
	go serve(fd)
	p := dir + "/f"
	open := func(fl int) int {
		h, err := syscall.Open(p, fl, 0)
		if err != nil {
			fmt.Println("open:", err)
		}
		return h
	}
	end := func(h int) string { n, err := syscall.Seek(h, 0, 2); return res(n, err) }
	stat := func() string { var st syscall.Stat_t; err := syscall.Stat(p, &st); return res(st.Size, err) }
	fstat := func(h int) string { var st syscall.Stat_t; err := syscall.Fstat(h, &st); return res(st.Size, err) }
	read := func(h int, off int64) string {
		n, err := syscall.Pread(h, make([]byte, page), off)
		return res(int64(n), err)
	}
	write := func(h int) string { n, err := syscall.Write(h, make([]byte, page)); return res(int64(n), err) }
	lose := func(dead bool) {
		mu.Lock()
		lost = dead
		size = page
		mu.Unlock()
	}
	expire := func() { time.Sleep(1200 * time.Millisecond) }

	h, a := open(syscall.O_RDWR), open(syscall.O_RDWR|syscall.O_APPEND)
	page2 := func() { lose(false); expire(); _ = stat(); _, _ = syscall.Pwrite(h, make([]byte, page), page) }
	step("a page written at 4096; lseek(END)", func() string { page2(); return end(h) })
	lose(true)
	step("lost, attributes still valid: lseek(END)", func() string { return end(h) })
	step("lost, valid: pread(4096), its page cached", func() string { return read(h, page) })
	expire()
	step("lost, timed out: lseek(END)", func() string { return end(h) })
	step("lost, timed out: pread(4096), its page cached", func() string { return read(h, page) })
	step("lost, timed out: O_APPEND write", func() string { return write(a) })
	page2()
	lose(true)
	expire()
	step("lost, timed out: fstat", func() string { return fstat(h) })
	step("after that: lseek(END)", func() string { return end(h) })
	step("after that: O_APPEND write, over the lost page", func() string { return write(a) })
	page2()
	lose(true)
	expire()
	step("lost, timed out: stat", stat)
	page2()
	lose(true)
	expire()
	step("lost, timed out: the file opened again", func() string { return res(int64(open(syscall.O_RDWR)-h), nil) })
	step("after that: O_APPEND write", func() string { return write(a) })
	page2()
	m, err := syscall.Mmap(h, 0, 2*page, syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		fmt.Println("mmap:", err)
		return
	}
	mincore := func() string {
		v := make([]byte, 2)
		_, _, e := syscall.Syscall(syscall.SYS_MINCORE, uintptr(unsafe.Pointer(&m[0])), 2*page, uintptr(unsafe.Pointer(&v[0])))
		return fmt.Sprintf("pages held %v %v", v, e == 0)
	}
	fault := func(off int) (s string) { // through write(2) into a pipe, which answers EFAULT where a load would raise SIGBUS
		var pp [2]int
		_ = syscall.Pipe(pp[:])
		n, err := syscall.Write(pp[1], m[off:off+1])
		return res(int64(n), err)
	}
	step("mmap, before the loss: touch page 1", func() string { return fault(page) })
	lose(true)
	expire()
	step("lost, timed out: touch page 1 through the map", func() string { return fault(page) + "; " + mincore() })
	step("stat", stat)
	step("after that: touch page 1 through the map", func() string { return fault(page) + "; " + mincore() })
	step("lseek(SEEK_DATA)", func() string { n, err := syscall.Seek(h, 0, 3); return res(n, err) })
	// The process serves its own file, so it lets go of it while it still can.
	_ = syscall.Munmap(m)
	for x := h; x < h+64; x++ {
		_ = syscall.Close(x)
	}
}
