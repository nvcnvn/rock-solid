package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// aligned is n bytes at a page's start, as an O_DIRECT call of whole pages takes them, each 8 bytes
// of which name the call and their place in it.
func aligned(call uint64, n int) []byte {
	b := make([]byte, n+4096)
	off := -int(uintptr(unsafe.Pointer(&b[0]))) & 4095
	b = b[off : off+n : off+n]
	for i := 0; i+8 <= n; i += 8 {
		*(*uint64)(unsafe.Pointer(&b[i])) = call<<32 | uint64(i)
	}
	return b
}

// Two nodes append in turn, under the file's lock, with O_DIRECT: calls of 1 MiB, which the kernel
// sends as 8 WRITEs at once, and small ones, some from just before a chunk's end. Each call's bytes
// lie whole at the end of the file as its lock's holder found it, read by the other node under the
// lock, buffered or sent through. Needs root and RS_FUSE_DIR.
func TestALargeDirectAppendUnderALockLandsWhole(t *testing.T) {
	for _, off := range []string{"", "1"} {
		t.Run("nobuffer="+off, func(t *testing.T) {
			t.Setenv("RS_NO_WRITE_BACK", off)
			mnts := twoMounts(t)
			var fs, rd [2]*os.File
			for i, mnt := range mnts {
				var err error
				if fs[i], err = os.OpenFile(filepath.Join(mnt, "log"), os.O_RDWR|os.O_CREATE|os.O_APPEND|unix.O_DIRECT, 0o644); err != nil {
					t.Fatal(err)
				}
				if rd[i], err = os.OpenFile(filepath.Join(mnt, "log"), os.O_RDONLY|unix.O_DIRECT, 0); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = fs[i].Close(); _ = rd[i].Close() })
			}
			large, bad, crossed, first := 0, 0, 0, ""
			start := time.Now()
			for call := uint64(1); call <= 300 && time.Since(start) < 30*time.Second; call++ {
				k := int(call/2) % 2
				lock := unix.Flock_t{Type: unix.F_WRLCK}
				if err := unix.FcntlFlock(fs[k].Fd(), unix.F_SETLKW, &lock); err != nil {
					t.Fatal(err)
				}
				var st unix.Stat_t
				if err := unix.Fstat(int(fs[k].Fd()), &st); err != nil {
					t.Fatal(err)
				}
				n := 1 << 20
				if call%2 == 0 {
					n = 4096
					if left := int(core.ChunkSize - uint64(st.Size)%core.ChunkSize); call%6 == 0 && left > 8192 && left <= 2<<20 {
						n = left - 8192
					}
				}
				data := aligned(call, n)
				if got, err := unix.Write(int(fs[k].Fd()), data); got != n || err != nil {
					t.Fatalf("call %d wrote %d of %d bytes: %v", call, got, n, err)
				}
				lock.Type = unix.F_UNLCK
				if err := unix.FcntlFlock(fs[k].Fd(), unix.F_SETLK, &lock); err != nil {
					t.Fatal(err)
				}
				if n > 128<<10 {
					large++
				}
				if uint64(st.Size)/core.ChunkSize != uint64(st.Size+int64(n)-1)/core.ChunkSize {
					crossed++
				}
				back, held := aligned(0, n), unix.Flock_t{Type: unix.F_RDLCK}
				if err := unix.FcntlFlock(rd[1-k].Fd(), unix.F_SETLKW, &held); err != nil {
					t.Fatal(err)
				}
				got, err := unix.Pread(int(rd[1-k].Fd()), back, st.Size)
				if err != nil {
					t.Fatalf("call %d read back at %d: %v", call, st.Size, err)
				}
				held.Type = unix.F_UNLCK
				if err := unix.FcntlFlock(rd[1-k].Fd(), unix.F_SETLK, &held); err != nil {
					t.Fatal(err)
				}
				if got == n && bytes.Equal(back, data) {
					continue
				}
				if bad++; first == "" {
					at := 0
					for at < got && back[at] == data[at] {
						at++
					}
					first = fmt.Sprintf("call %d of %d bytes at %d: %d bytes there, the first wrong one at %d", call, n, st.Size, got, at)
				}
			}
			t.Logf("%d calls of more than 128 KiB, %d across a chunk's end", large, crossed)
			if large < 20 || crossed == 0 {
				t.Errorf("too few calls to tell")
			}
			if bad > 0 {
				t.Errorf("%d calls landed out of place; the first, %s", bad, first)
			}
		})
	}
}
