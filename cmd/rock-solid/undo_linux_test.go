package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Two nodes append to a log with O_DIRECT, each under its lock. When a call of node 0's fails, the
// kernel truncates the log to the size it last heard, from before node 1's append: that append stays,
// and so does node 0's own before the call, whether the kernel fails the call before it sends a WRITE,
// for a bad address, or the daemon fails WRITEs of it, for a full volume. A program's ftruncate to that
// same size cuts. Needs root and RS_FUSE_DIR.
func TestAFailedDirectWriteCutsNothingOfTheOtherNodes(t *testing.T) {
	const page, volume = 4096, 1 << 30
	mnts := twoMounts(t)
	badAddress := func(fd int) unix.Errno {
		_, _, e := unix.Syscall(unix.SYS_WRITE, uintptr(fd), uintptr(unsafe.Pointer(nil)), page)
		return e
	}
	badAddressAt := func(off uintptr) func(int) unix.Errno {
		return func(fd int) unix.Errno {
			_, _, e := unix.Syscall6(unix.SYS_PWRITE64, uintptr(fd), uintptr(unsafe.Pointer(nil)), page, off, 0, 0)
			return e
		}
	}
	for _, tc := range []struct {
		name   string
		flags  int
		setfl  bool
		own    bool
		fail   func(fd int) unix.Errno
		errno  unix.Errno
		filled bool
	}{
		{name: "append-of-a-bad-address", flags: unix.O_APPEND | unix.O_DIRECT, fail: badAddress, errno: unix.EFAULT},
		{name: "append-of-a-bad-address-after-an-append", flags: unix.O_APPEND | unix.O_DIRECT, own: true, fail: badAddress, errno: unix.EFAULT},
		{name: "append-of-a-bad-address-o-direct-set-later", flags: unix.O_APPEND, setfl: true, fail: badAddress, errno: unix.EFAULT},
		{name: "write-of-a-bad-address-at-an-offset", flags: unix.O_DIRECT, fail: badAddressAt(page), errno: unix.EFAULT},
		{name: "append-to-a-full-volume", flags: unix.O_APPEND | unix.O_DIRECT, own: true, filled: true, errno: unix.ENOSPC, fail: func(fd int) unix.Errno {
			_, err := unix.Write(fd, aligned(9, 2<<20))
			e, _ := err.(unix.Errno)
			return e
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var fs [2]*os.File
			for i, mnt := range mnts {
				var err error
				if fs[i], err = os.OpenFile(filepath.Join(mnt, tc.name), os.O_RDWR|os.O_CREATE|tc.flags, 0o644); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = fs[i].Close() })
			}
			lock := func(i int, typ int16) {
				t.Helper()
				if err := unix.FcntlFlock(fs[i].Fd(), unix.F_SETLKW, &unix.Flock_t{Type: typ}); err != nil {
					t.Fatal(err)
				}
			}
			var want []byte
			put := func(i int, call uint64) {
				t.Helper()
				b := aligned(call, page)
				if n, err := unix.Pwrite(int(fs[i].Fd()), b, int64(len(want))); n != page || err != nil {
					t.Fatal(n, err)
				}
				want = append(want, b...)
			}
			for i := range 2 {
				lock(i, unix.F_WRLCK)
				put(i, uint64(i+1))
				if err := unix.Fsync(int(fs[i].Fd())); err != nil {
					t.Fatal(err)
				}
				lock(i, unix.F_UNLCK)
			}
			if tc.setfl {
				if _, err := unix.FcntlInt(fs[0].Fd(), unix.F_SETFL, tc.flags|unix.O_DIRECT); err != nil {
					t.Fatal(err)
				}
			}
			if tc.filled {
				f, err := os.Create(filepath.Join(mnts[0], "fill"))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = f.Close(); _ = os.Remove(f.Name()) })
				if err := unix.Fallocate(int(f.Fd()), 0, 0, volume-1<<20); err != nil {
					t.Fatal(err)
				}
			}
			lock(0, unix.F_WRLCK)
			if tc.own {
				put(0, 3)
			}
			if e := tc.fail(int(fs[0].Fd())); e != tc.errno {
				t.Fatalf("the call failed with %v, want %v", e, tc.errno)
			}
			if err := unix.Fsync(int(fs[0].Fd())); err != nil {
				t.Error("fsync after the failed call:", err)
			}
			lock(0, unix.F_UNLCK)
			lock(1, unix.F_WRLCK)
			got := aligned(0, 4*page)
			if n, err := unix.Pread(int(fs[1].Fd()), got, 0); err != nil || !bytes.Equal(got[:max(n, 0)], want) {
				t.Errorf("the other node reads %d bytes, %v, want the %d acknowledged", n, err, len(want))
			}
			lock(1, unix.F_UNLCK)
			lock(0, unix.F_WRLCK)
			if err := unix.Ftruncate(int(fs[0].Fd()), page); err != nil {
				t.Error("ftruncate:", err)
			}
			lock(0, unix.F_UNLCK)
			lock(1, unix.F_WRLCK)
			var st unix.Stat_t
			if err := unix.Fstat(int(fs[1].Fd()), &st); err != nil || st.Size != page {
				t.Errorf("after the program's ftruncate to %d the size is %d, %v", page, st.Size, err)
			}
			lock(1, unix.F_UNLCK)
		})
	}
}

// Two nodes write ranges of their own of one file with O_DIRECT and no lock. Node 1's page at 12 MiB is
// acknowledged, not synced, as node 0's 2 MiB write at 4 KiB finds the volume full midway and its
// kernel undoes it. Node 1's fsync then answers 0: its page is there, and node 0 stats, reads and
// appends by the size it gave the file. Needs root and RS_FUSE_DIR.
func TestAFailedDirectWriteLeavesTheOtherNodesUnsyncedPage(t *testing.T) {
	const page, volume, far = 4096, 1 << 30, 12 << 20
	mnts := twoMounts(t)
	open := func(i int, flags int) int {
		t.Helper()
		fd, err := unix.Open(filepath.Join(mnts[i], "ranges"), unix.O_RDWR|unix.O_CREAT|unix.O_DIRECT|flags, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = unix.Close(fd) })
		return fd
	}
	put := func(fd int, call uint64, off int64) {
		t.Helper()
		if n, err := unix.Pwrite(fd, aligned(call, page), off); n != page || err != nil {
			t.Fatal(n, err)
		}
	}
	sync := func(fd int) {
		t.Helper()
		if err := unix.Fsync(fd); err != nil {
			t.Fatal(err)
		}
	}
	mine := open(0, 0)
	put(mine, 1, 0)
	sync(mine)
	other := open(1, 0)
	put(other, 2, far)

	fill, err := os.Create(filepath.Join(mnts[0], "fill"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fill.Close(); _ = os.Remove(fill.Name()) })
	if err := unix.Fallocate(int(fill.Fd()), 0, 0, volume-1<<20); err != nil {
		t.Fatal(err)
	}
	if n, err := unix.Pwrite(mine, aligned(3, 2<<20), page); err != unix.ENOSPC {
		t.Fatalf("the call on a full volume answered %d, %v, want ENOSPC", n, err)
	}
	sync(other)
	for i, fd := range []int{mine, other} {
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil || st.Size != far+page {
			t.Errorf("node %d sees %d bytes, %v, want %d", i, st.Size, err, far+page)
		}
		got := aligned(0, page)
		if n, err := unix.Pread(fd, got, far); n != page || err != nil || !bytes.Equal(got, aligned(2, page)) {
			t.Errorf("node %d reads %d bytes, %v, of the page node 1 synced, or not that page", i, n, err)
		}
	}
	if err := unix.Ftruncate(int(fill.Fd()), 0); err != nil {
		t.Fatal(err)
	}
	app := open(0, unix.O_APPEND)
	// The mount goes by the volume's room as it last read it.
	n, err := unix.Write(app, aligned(4, page))
	for end := time.Now().Add(20 * time.Second); err == unix.ENOSPC && time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		n, err = unix.Write(app, aligned(4, page))
	}
	if n != page || err != nil {
		t.Fatal(n, err)
	}
	sync(app)
	got := aligned(0, 2*page)
	if n, err := unix.Pread(mine, got, far); n != 2*page || err != nil || !bytes.Equal(got, append(aligned(2, page), aligned(4, page)...)) {
		t.Errorf("node 0's append after it: %d bytes, %v, from node 1's page on, or not both pages", n, err)
	}
}

// Two nodes each write three quarters of a volume with O_DIRECT, the first not calling fsync: the second is
// refused once the volume is full but for what two raises of the first's allocation add. Needs root and
// RS_FUSE_DIR.
func TestDirectGrowthCountsInTheVolumesSizeOnTheOtherNode(t *testing.T) {
	const page, chunk, volume, raises = 4096, 4 << 20, 1 << 30, 2 * 16 * 4 << 20
	mnts := twoMounts(t)
	var ends [2]int64
	for i, mnt := range mnts {
		fd, err := unix.Open(filepath.Join(mnt, []string{"a", "b"}[i]), unix.O_RDWR|unix.O_CREAT|unix.O_DIRECT, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = unix.Close(fd) })
		for off := int64(chunk - page); off < volume*3/4; off += chunk {
			if _, err := unix.Pwrite(fd, aligned(1, page), off); err == unix.ENOSPC && i == 1 {
				break
			} else if err != nil {
				t.Fatal(err)
			}
			ends[i] = off + page
		}
	}
	if sum := ends[0] + ends[1]; sum > volume+raises {
		t.Errorf("the volume of %d MiB holds files of %d and %d MiB", volume>>20, ends[0]>>20, ends[1]>>20)
	}
	t.Logf("node 0 wrote %d MiB of the volume's %d, then node 1 %d", ends[0]>>20, volume>>20, ends[1]>>20)
}
