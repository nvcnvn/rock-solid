package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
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
