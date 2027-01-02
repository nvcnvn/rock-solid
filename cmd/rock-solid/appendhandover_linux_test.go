package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/frontend/fuse"
)

func record(n byte) []byte { return bytes.Repeat([]byte{n}, 64) }

func lockFile(t *testing.T, f *os.File, typ int16) {
	t.Helper()
	l := unix.Flock_t{Type: typ}
	if err := unix.FcntlFlock(f.Fd(), unix.F_SETLKW, &l); err != nil {
		t.Fatal(err)
	}
}

func appendRecord(t *testing.T, f *os.File, n byte) {
	t.Helper()
	if _, err := unix.Write(int(f.Fd()), record(n)); err != nil {
		t.Fatal(err)
	}
}

func readLog(t *testing.T, f *os.File) []byte {
	t.Helper()
	b := make([]byte, 4096)
	n, err := unix.Pread(int(f.Fd()), b, 0)
	if err != nil {
		t.Fatal(err)
	}
	return b[:n]
}

// heads is the first byte of each record in b.
func heads(b []byte) (h []byte) {
	for i := 0; i < len(b); i += 64 {
		h = append(h, b[i])
	}
	return h
}

func openOnBoth(t *testing.T, mnts [2]string, name string) (f [2]*os.File) {
	for i := range f {
		var err error
		if f[i], err = os.OpenFile(filepath.Join(mnts[i], name), os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o644); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f[i].Close() })
	}
	return f
}

func under(t *testing.T, f *os.File, do func()) {
	t.Helper()
	lockFile(t, f, unix.F_WRLCK)
	do()
	lockFile(t, f, unix.F_UNLCK)
}

// storedRecords is what the storage nodes hold of f's file, as an O_DIRECT read under the lock returns it.
func storedRecords(t *testing.T, f *os.File) (got []byte) {
	t.Helper()
	d, err := os.OpenFile(f.Name(), os.O_RDONLY|unix.O_DIRECT, 0)
	if err != nil {
		t.Fatal(err)
	}
	b := aligned(0, 128<<10)
	l := unix.Flock_t{Type: unix.F_RDLCK}
	if err := unix.FcntlFlock(d.Fd(), unix.F_SETLKW, &l); err != nil {
		t.Fatal(err)
	}
	n, err := unix.Pread(int(d.Fd()), b, 0)
	if err != nil {
		t.Fatal(err)
	}
	_ = d.Close()
	return heads(b[:n])
}

func cutLog(t *testing.T, f *os.File, n int64) {
	t.Helper()
	if err := unix.Ftruncate(int(f.Fd()), n); err != nil {
		t.Fatal(err)
	}
}

func wantRecords(t *testing.T, what string, got []byte, want ...byte) {
	t.Helper()
	if !bytes.Equal(got, want) {
		t.Errorf("%s: records %v, not %v", what, got, want)
	}
}

// Case (a): programs that only append with O_APPEND and read and write, all under the lock.
func lockedAppends(t *testing.T, mnts [2]string) {
	t.Run("a/handover,read,rewrite", func(t *testing.T) {
		f := openOnBoth(t, mnts, "a")
		under(t, f[0], func() { appendRecord(t, f[0], 1); readLog(t, f[0]) })
		under(t, f[1], func() { appendRecord(t, f[1], 2) })
		under(t, f[0], func() { appendRecord(t, f[0], 3) })
		under(t, f[1], func() { appendRecord(t, f[1], 4) })
		under(t, f[0], func() {
			b := readLog(t, f[0])
			wantRecords(t, "READ by the holder", heads(b), 1, 2, 3, 4)
			cutLog(t, f[0], 0)
			if _, err := unix.Write(int(f[0].Fd()), b); err != nil {
				t.Fatal(err)
			}
		})
		wantRecords(t, "STORED once the holder wrote back what it read", storedRecords(t, f[1]), 1, 2, 3, 4)
	})
	t.Run("a/cut,handover,append,read", func(t *testing.T) {
		f := openOnBoth(t, mnts, "b")
		under(t, f[0], func() { appendRecord(t, f[0], 1); readLog(t, f[0]) })
		under(t, f[1], func() { appendRecord(t, f[1], 2) })
		under(t, f[0], func() { appendRecord(t, f[0], 3); cutLog(t, f[0], 0) })
		under(t, f[1], func() { appendRecord(t, f[1], 4) })
		under(t, f[0], func() {
			appendRecord(t, f[0], 5)
			wantRecords(t, "READ by the holder", heads(readLog(t, f[0])), 4, 5)
		})
		wantRecords(t, "STORED", storedRecords(t, f[1]), 4, 5)
	})
}

// appendsBesideReaders has the two nodes append in turn, n times, beside readers on the first that take no lock. Where the grant did not ask
// the kernel for the size, the holder may read a record wrong, but each is stored.
func appendsBesideReaders(t *testing.T, mnts [2]string, n int, asked bool) {
	f := openOnBoth(t, mnts, "c")
	var stop atomic.Bool
	var wg sync.WaitGroup
	for range 4 {
		o, err := os.Open(f[0].Name())
		if err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer o.Close()
			b := make([]byte, 4096)
			for !stop.Load() {
				_, _ = unix.Pread(int(o.Fd()), b, 0)
			}
		}()
	}
	rounds, short, wrong, lost, lostBack := 0, 0, 0, 0, 0
	for ; rounds < n; rounds++ {
		under(t, f[0], func() { cutLog(t, f[0], 0); appendRecord(t, f[0], 1); readLog(t, f[0]) })
		under(t, f[1], func() { appendRecord(t, f[1], 2) })
		var b []byte
		under(t, f[0], func() { appendRecord(t, f[0], 3); b = readLog(t, f[0]) })
		stored := storedRecords(t, f[1])
		if !bytes.Equal(stored, []byte{1, 2, 3}) {
			lost++
		}
		if got := heads(b); !bytes.Equal(got, []byte{1, 2, 3}) {
			t.Logf("round %d: read %v, stored %v", rounds, got, stored)
			if bytes.HasPrefix([]byte{1, 2, 3}, got) {
				short++
			} else {
				wrong++
			}
			under(t, f[0], func() { // A program that writes back what it read under the lock.
				cutLog(t, f[0], 0)
				_, _ = unix.Write(int(f[0].Fd()), b)
			})
			if !bytes.Equal(storedRecords(t, f[1]), []byte{1, 2, 3}) {
				lostBack++
			}
		}
	}
	stop.Store(true)
	wg.Wait()
	s := fmt.Sprintf("%d rounds: %d STORED wrong by the appends, %d reads short, %d of wrong bytes, %d of those STORED wrong once written back", rounds, lost, short, wrong, lostBack)
	if t.Log(s); lost > 0 || asked && short+wrong > 0 {
		t.Error(s)
	}
}

// mappedBesideWriters has the two nodes append in turn to a file whose first pages processes of the first node write all the
// while under no lock, so that its kernel discards most answers with the size.
func mappedBesideWriters(t *testing.T, mnts [2]string) {
	f := openOnBoth(t, mnts, "d")
	const own = 16 * 4096
	if _, err := unix.Write(int(f[0].Fd()), make([]byte, own)); err != nil {
		t.Fatal(err)
	}
	var stop atomic.Bool
	var wg sync.WaitGroup
	for i := range 8 {
		w, err := os.OpenFile(f[0].Name(), os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		wg.Go(func() {
			defer w.Close()
			for !stop.Load() {
				_, _ = unix.Pwrite(int(w.Fd()), make([]byte, 4096), int64(i)*4096)
			}
		})
	}
	mem, err := unix.Mmap(int(f[0].Fd()), own, 4096, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		t.Fatal(err)
	}
	longest := time.Duration(0)
	for round := range 100 {
		under(t, f[1], func() { cutLog(t, f[1], own); appendRecord(t, f[1], 1); appendRecord(t, f[1], 2) })
		start := time.Now()
		under(t, f[0], func() {
			longest = max(longest, time.Since(start))
			mem[0] = 7
			appendRecord(t, f[0], 3)
			if err := unix.Msync(mem, unix.MS_SYNC); err != nil {
				t.Fatal(err)
			}
		})
		if got := storedRecords(t, f[1])[own/64:]; !bytes.Equal(got, []byte{7, 2, 3}) {
			t.Errorf("round %d: records %v are stored, not [7 2 3]", round, got)
			break
		}
	}
	stop.Store(true)
	wg.Wait()
	_ = unix.Munmap(mem)
	t.Logf("the longest wait for the lock was %v", longest)
}

// Case (b): the holder also writes the page of the log's end through a shared mapping, under the lock.
func mappedAppends(t *testing.T, mnts [2]string, cuts bool) {
	for _, c := range []struct {
		name      string
		cut, stat bool
	}{{"b/mapped", false, false}, {"b/mapped,fstat", false, true}, {"b/mapped,cut elsewhere", true, false}} {
		if c.cut && !cuts {
			continue
		}
		t.Run(c.name, func(t *testing.T) {
			f := openOnBoth(t, mnts, "m"+fmt.Sprint(c.cut, c.stat))
			under(t, f[0], func() {
				appendRecord(t, f[0], 1)
				if c.cut {
					appendRecord(t, f[0], 5)
					appendRecord(t, f[0], 6)
				}
				readLog(t, f[0])
			})
			mem, err := unix.Mmap(int(f[0].Fd()), 0, 4096, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
			if err != nil {
				t.Fatal(err)
			}
			under(t, f[1], func() {
				if c.cut {
					cutLog(t, f[1], 64)
				}
				appendRecord(t, f[1], 2)
				if c.cut {
					cutLog(t, f[1], 64)
				}
			})
			under(t, f[0], func() {
				mem[0] = 7
				appendRecord(t, f[0], 3)
				if c.stat {
					var st unix.Stat_t
					_ = unix.Fstat(int(f[0].Fd()), &st)
				}
				if err := unix.Msync(mem, unix.MS_SYNC); err != nil {
					t.Fatal(err)
				}
			})
			_ = unix.Munmap(mem)
			want := []byte{7, 2, 3}
			if c.cut {
				want = []byte{7, 3}
			}
			wantRecords(t, "STORED", storedRecords(t, f[1]), want...)
		})
	}
}

// Appends under a lock that another node held since: the holder reads every record, and the storage nodes keep each, also where the
// holder writes the log's last page through a mapping. Without a holder that can ask the kernel for the size, two cases are not covered
// (docs/design/lock-page-drop.md, "Where the holder can't ask"): a file another node cut, and readers without the lock.
// RS_APPEND_ROUNDS is how many rounds run beside such readers. Needs root and RS_FUSE_DIR.
func TestAppendsUnderALockOfTwoNodes(t *testing.T) {
	rounds := 1000
	if n, err := strconv.Atoi(os.Getenv("RS_APPEND_ROUNDS")); err == nil {
		rounds = n
	}
	t.Run("holder", func(t *testing.T) {
		sock := filepath.Join(t.TempDir(), "holder.sock")
		l, err := fuse.Listen(sock)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Close() })
		go func() { _ = fuse.NewHolder().Serve(l) }()
		m := twoMounts(t, "-holder "+sock)
		lockedAppends(t, m)
		mappedAppends(t, m, true)
		t.Run("b/beside writers", func(t *testing.T) { mappedBesideWriters(t, m) })
		t.Run("a/beside readers", func(t *testing.T) { appendsBesideReaders(t, m, rounds, true) })
	})
	t.Run("no holder", func(t *testing.T) {
		m := twoMounts(t)
		lockedAppends(t, m)
		mappedAppends(t, m, false)
		t.Run("a/beside readers", func(t *testing.T) { appendsBesideReaders(t, m, rounds, false) })
	})
}

// A local file system keeps every record in the same cases.
func TestAppendsUnderALockOnALocalFileSystem(t *testing.T) {
	if os.Getenv("RS_FUSE_DIR") == "" {
		t.Skip("RS_FUSE_DIR names no directory")
	}
	d, err := os.MkdirTemp(os.Getenv("RS_FUSE_DIR"), "local")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	mappedAppends(t, [2]string{d, d}, true)
}
