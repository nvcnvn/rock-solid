package main

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// roomy retries call while it finds no space: a mount goes by the volume's room as it last read it.
func roomy(call func() error) error {
	err := call()
	for end := time.Now().Add(20 * time.Second); err == unix.ENOSPC && time.Now().Before(end); err = call() {
		time.Sleep(50 * time.Millisecond)
	}
	return err
}

// TestReviewUndoing reviews the kernel's undoing of a failed O_DIRECT call on two mounts. Needs root and
// RS_FUSE_DIR.
func TestReviewUndoing(t *testing.T) {
	const page = 4096
	mnts := twoMounts(t)
	open := func(t *testing.T, i int, name string, flags int) int {
		t.Helper()
		fd, err := unix.Open(filepath.Join(mnts[i], name), unix.O_RDWR|unix.O_CREAT|flags, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = unix.Close(fd) })
		return fd
	}
	must := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	put := func(t *testing.T, fd int, call uint64, n int, off int64) {
		t.Helper()
		for end := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			k, err := unix.Pwrite(fd, aligned(call, n), off)
			if k == n && err == nil {
				return
			}
			// The mount goes by the volume's room as it last read it.
			if err != unix.ENOSPC || time.Now().After(end) {
				t.Fatal(k, err)
			}
		}
	}
	size := func(t *testing.T, fd int) int64 {
		t.Helper()
		var st unix.Stat_t
		must(t, unix.Fstat(fd, &st))
		return st.Size
	}
	// failed has a 2 MiB direct call at off fail for a volume full midway, and frees the volume.
	failed := func(t *testing.T, fd int, off int64) {
		t.Helper()
		f, err := os.Create(filepath.Join(mnts[0], "fill"))
		must(t, err)
		var filled int64
		for full, end := 0, time.Now().Add(30*time.Second); full < 2; time.Sleep(1100 * time.Millisecond) {
			var fs unix.Statfs_t
			must(t, unix.Statfs(mnts[0], &fs))
			switch free := int64(fs.Bavail) * fs.Bsize; {
			case time.Now().After(end):
				t.Fatalf("the volume never filled: %d free", free)
			case free <= 1<<20+(64<<10):
				full++
			case unix.Fallocate(int(f.Fd()), 0, filled, free-(1<<20)) == nil:
				filled, full = filled+free-(1<<20), 0
			}
		}
		n, err := unix.Pwrite(fd, aligned(77, 2<<20), off)
		if err != unix.ENOSPC {
			t.Fatalf("the call on a full volume answered %d, %v", n, err)
		}
		must(t, f.Truncate(0))
		must(t, roomy(func() error { return unix.Fallocate(int(f.Fd()), 0, 0, 1<<29) }))
		must(t, f.Truncate(0))
		must(t, f.Close())
	}
	zeros := func(t *testing.T, who string, fd int, from, to int64) {
		t.Helper()
		b := aligned(0, int(to-from))
		n, err := unix.Pread(fd, b, from)
		if err != nil || n != len(b) {
			t.Errorf("%s: read %d of %d, %v", who, n, len(b), err)
		}
		for i := 0; i < n; i += page {
			if !bytes.Equal(b[i:i+page], make([]byte, page)) {
				t.Errorf("%s: the gap's page at %d holds call %d's bytes", who, from+int64(i), *(*uint64)(unsafe.Pointer(&b[i]))>>32)
				return
			}
		}
	}

	t.Run("cache", func(t *testing.T) {
		d, c := open(t, 0, "cache", unix.O_DIRECT), open(t, 0, "cache", 0)
		put(t, c, 1, page, 0)
		must(t, unix.Fsync(c))
		_, _ = unix.Pread(c, make([]byte, 64<<10), 0)
		failed(t, d, page)
		if s := size(t, c); s != page {
			t.Errorf("the next stat: %d", s)
		}
		for _, fd := range []int{c, d} {
			if n, err := unix.Pread(fd, aligned(0, page), page); n != 0 || err != nil {
				t.Errorf("a read past the end: %d, %v", n, err)
			}
		}
		m, err := unix.Mmap(c, 0, 2*page, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
		must(t, err)
		if !bytes.Equal(m[:page], aligned(1, page)) {
			t.Error("the mapping's first page is not call 1's")
		}
		func() {
			defer debug.SetPanicOnFault(debug.SetPanicOnFault(true))
			defer func() {
				if recover() == nil {
					t.Error("a load past the file's end in a mapping gave a byte, want SIGBUS")
				}
			}()
			t.Log(m[page])
		}()
		must(t, unix.Munmap(m))
		app := open(t, 0, "cache", unix.O_APPEND)
		put(t, app, 2, page, 0)
		if s := size(t, c); s != 2*page {
			t.Errorf("after an append: %d", s)
		}
		got := make([]byte, 3*page)
		if n, _ := unix.Pread(c, got, 0); n != 2*page || !bytes.Equal(got[page:2*page], aligned(2, page)) {
			t.Errorf("a cached read after the append: %d bytes, or not its", n)
		}
	})

	for _, tc := range []struct {
		name string
		by   int
		grow func(t *testing.T, fd int)
	}{
		{"write", 0, func(t *testing.T, fd int) { put(t, fd, 3, page, 3<<20) }},
		{"write-by-the-other", 1, func(t *testing.T, fd int) { put(t, fd, 3, page, 3<<20) }},
		{"truncate", 0, func(t *testing.T, fd int) {
			must(t, roomy(func() error { return unix.Ftruncate(fd, 3<<20+page) }))
		}},
		{"truncate-by-the-other", 1, func(t *testing.T, fd int) {
			must(t, roomy(func() error { return unix.Ftruncate(fd, 3<<20+page) }))
		}},
		{"fallocate", 0, func(t *testing.T, fd int) {
			must(t, roomy(func() error { return unix.Fallocate(fd, 0, 3<<20, page) }))
		}},
		{"fallocate-by-the-other", 1, func(t *testing.T, fd int) {
			must(t, roomy(func() error { return unix.Fallocate(fd, 0, 3<<20, page) }))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fds := [2]int{open(t, 0, tc.name, unix.O_DIRECT), open(t, 1, tc.name, unix.O_DIRECT)}
			put(t, fds[0], 1, page, 0)
			must(t, unix.Fsync(fds[0]))
			for round := range 2 { // the second over a gap once settled
				failed(t, fds[0], page)
				tc.grow(t, fds[tc.by])
				must(t, unix.Fsync(fds[tc.by]))
				for i := range fds {
					c := open(t, i, tc.name, 0)
					zeros(t, "cached", c, page, 3<<20)
					zeros(t, "direct", fds[i], page, 3<<20)
				}
				if round == 0 {
					must(t, unix.Ftruncate(fds[0], page))
				}
			}
		})
	}

	// One process's direct calls fail past the end, each undone, as others of the node and the other node
	// write ranges of their own.
	t.Run("beside", func(t *testing.T) {
		const calls = 400
		time.Sleep(3 * time.Second) // the other node's mount reads the volume's room again
		var wg sync.WaitGroup
		var stop atomic.Bool
		writer := func(i int, base int64, flags int) {
			fd := open(t, i, "beside", flags)
			wg.Add(1)
			go func() {
				defer wg.Done()
				for k := int64(0); k < calls; k++ {
					off := base + k*4*page
					if n, err := unix.Pwrite(fd, aligned(uint64(off), page), off); n != page || err != nil {
						t.Errorf("write at %d: %d, %v", off, n, err)
						return
					}
					var st unix.Stat_t
					if err := unix.Fstat(fd, &st); err != nil || st.Size < off+page {
						t.Errorf("node %d: %d bytes, %v, after a write to %d was acknowledged", i, st.Size, err, off+page)
						return
					}
					if k%16 == 15 {
						if err := unix.Fsync(fd); err != nil {
							t.Error(err)
							return
						}
					}
				}
				if err := unix.Fsync(fd); err != nil {
					t.Error(err)
				}
			}()
		}
		writer(0, 0, 0)
		writer(0, page, unix.O_DIRECT)
		writer(1, 2*page, unix.O_DIRECT)
		bad := open(t, 0, "beside", unix.O_DIRECT)
		var fails atomic.Int64
		done := make(chan struct{})
		// A buffer whose second half is not mapped: some WRITEs go out before the kernel fails the call.
		m, err := unix.Mmap(-1, 0, 4<<20, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
		must(t, err)
		must(t, unix.Mprotect(m[2<<20:], unix.PROT_NONE))
		go func() {
			defer close(done)
			for k := 0; !stop.Load(); k++ {
				var st unix.Stat_t
				_ = unix.Fstat(bad, &st)
				p := uintptr(unsafe.Pointer(&m[2<<20]))
				if _, _, e := unix.Syscall6(unix.SYS_PWRITE64, uintptr(bad), p, page, uintptr(st.Size)+64*page, 0, 0); e == unix.EFAULT {
					fails.Add(1)
				}
			}
		}()
		wg.Wait()
		stop.Store(true)
		<-done
		t.Logf("%d calls failed and were undone", fails.Load())
		for i := range 2 {
			fd := open(t, i, "beside", unix.O_DIRECT)
			lost := 0
			for k := int64(0); k < calls; k++ {
				for w := range int64(3) {
					off, b := w*page+k*4*page, aligned(0, page)
					if n, _ := unix.Pread(fd, b, off); n != page || !bytes.Equal(b, aligned(uint64(off), page)) {
						lost++
					}
				}
			}
			if lost > 0 {
				t.Errorf("node %d misses %d acknowledged and synced pages", i, lost)
			}
		}
	})

	// A file only this node writes: a program whose ftruncate goes through an io_uring.
	t.Run("ring", func(t *testing.T) {
		d := open(t, 0, "ring", unix.O_DIRECT)
		put(t, d, 1, 2*page, 0)
		must(t, unix.Fsync(d))
		r := newRing(t)
		cut := func(to uint64) unix.Errno { return unix.Errno(-r.do(55, 0, int32(d), to, nil, 0, 0, 0)) }
		if e := cut(2*page - 512); e != 0 {
			t.Fatalf("before any failure: %v", e)
		}
		put(t, d, 1, 2*page, 0)
		must(t, unix.Fsync(d))
		failed(t, d, 2*page)
		_ = size(t, d)
		for k := range 3 {
			t.Logf("ftruncate %d after a write() that failed and was undone: errno %d", k, cut(page))
			put(t, d, 1, 2*page, 0)
		}
	})
}

// Two nodes each write three quarters of the volume with O_DIRECT, the second 12 s after the first, which has
// not called fsync. "Writers on several nodes can overshoot a PVC's size by a few seconds' writes."
func TestReviewDirectGrowthCountsOnTheOtherNode(t *testing.T) {
	const page, chunk, volume = 4096, 4 << 20, 1 << 30
	mnts := twoMounts(t)
	for _, flags := range []int{0, unix.O_DIRECT} {
		var fds [2]int
		var ends [2]int64
		for i := range fds {
			fd, err := unix.Open(filepath.Join(mnts[i], []string{"a", "b"}[i]), unix.O_RDWR|unix.O_CREAT|flags, 0o644)
			if err != nil {
				t.Fatal(err)
			}
			fds[i] = fd
			for off := int64(chunk - page); off < volume*3/4; off += chunk {
				if _, err := unix.Pwrite(fd, aligned(1, page), off); err != nil {
					break
				}
				ends[i] = off + page
			}
			time.Sleep(12 * time.Second)
		}
		var seen unix.Stat_t
		if err := unix.Stat(filepath.Join(mnts[1], "a"), &seen); err != nil {
			t.Fatal(err)
		}
		for i, fd := range fds {
			if err := unix.Fsync(fd); err != nil {
				t.Errorf("node %d: %v", i, err)
			}
		}
		t.Logf("O_DIRECT %t: of a volume of %d MiB node 0 wrote %d MiB, node 1 saw %d MiB of them and wrote %d MiB", flags != 0, volume>>20, ends[0]>>20, seen.Size>>20, ends[1]>>20)
		if sum := ends[0] + ends[1]; sum > volume+volume/4 {
			t.Errorf("O_DIRECT %t: the volume of %d MiB holds files of %d MiB", flags != 0, volume>>20, sum>>20)
		}
		for i, fd := range fds {
			_ = unix.Ftruncate(fd, 0)
			_ = unix.Close(fd)
			_ = i
		}
		time.Sleep(6 * time.Second)
	}
}
