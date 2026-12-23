package fuse

import (
	"errors"
	"fmt"
	"io/fs"
	"runtime"
	"syscall"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/ops"
)

// The call a thread waits in is read from its /proc syscall, looked at again while it is not yet
// asleep; an io_uring's worker, whose program counter is 0, and one that can't be read tell none.
func TestTheCallAThreadWaitsInComesFromItsProcSyscall(t *testing.T) {
	c := calls[runtime.GOARCH]
	line := func(nr int, pc string) string {
		return fmt.Sprintf("%d 0x3 0x0 0x1000 0x0 0x0 0x0 0x7ffd1000 %s\n", nr, pc)
	}
	for _, tc := range []struct {
		name  string
		lines []string
		want  fsclient.Call
	}{
		{"a write", []string{line(c.write[0], "0x7f01")}, fsclient.CallWrite},
		{"an ftruncate", []string{line(c.truncate[0], "0x7f01")}, fsclient.CallTruncate},
		{"not yet asleep", []string{"running\n", "running\n", line(c.write[0], "0x7f01")}, fsclient.CallWrite},
		{"never asleep", []string{"running\n"}, fsclient.CallUnknown},
		{"an io_uring's worker", []string{line(c.truncate[0], "0x0")}, fsclient.CallUnknown},
		{"io_uring_enter", []string{line(426, "0x7f01")}, fsclient.CallUnknown},
		{"in no call", []string{"-1 0x7ffd1000 0x7f01\n"}, fsclient.CallUnknown},
		{"unreadable", nil, fsclient.CallUnknown},
	} {
		i := 0
		if got := waitsIn(func() ([]byte, error) {
			if len(tc.lines) == 0 {
				return nil, errors.New("operation not permitted")
			}
			b := tc.lines[min(i, len(tc.lines)-1)]
			i++
			return []byte(b), nil
		}); got != tc.want {
			t.Errorf("%s: call %d, want %d", tc.name, got, tc.want)
		}
	}
}

// A read refused, or a program the kernel does not name, is kept for the mount's fact; a thread that has
// exited, or one read, leaves none.
func TestARefusedReadOfACallIsKept(t *testing.T) {
	read := func(err error) func() ([]byte, error) {
		return func() ([]byte, error) {
			return []byte(fmt.Sprintf("%d 0x3 0x0 0x1000 0x0 0x0 0x0 0x7ffd1000 0x7f01\n", calls[runtime.GOARCH].write[0])), err
		}
	}
	failed := func(err error) error { return &fs.PathError{Op: "read", Path: "/proc/9/syscall", Err: err} }
	for _, tc := range []struct {
		name string
		pid  uint32
		err  error
		want fsclient.Call
		kept bool
	}{
		{"read", 9, nil, fsclient.CallWrite, false},
		{"exited before the open", 9, failed(syscall.ENOENT), fsclient.CallUnknown, false},
		{"exited before the read", 9, failed(syscall.ESRCH), fsclient.CallUnknown, false},
		{"refused", 9, failed(syscall.EPERM), fsclient.CallUnknown, true},
		{"refused by a security module", 9, failed(syscall.EACCES), fsclient.CallUnknown, true},
		{"in no namespace of the mount's", 0, nil, fsclient.CallUnknown, true},
	} {
		d := New(Config{})
		if got := d.callOf(tc.pid, read(tc.err)); got != tc.want {
			t.Errorf("%s: call %d, want %d", tc.name, got, tc.want)
		}
		kept := d.Callers()
		if (kept != "") != tc.kept {
			t.Errorf("%s: kept %q, want one kept %t", tc.name, kept, tc.kept)
		}
		if got := d.callOf(9, read(nil)); got != fsclient.CallWrite {
			t.Errorf("%s: the next thread's call is %d, want its write", tc.name, got)
		}
		var f ops.Mount
		if d.Fact(1, &f); f.Callers != kept {
			t.Errorf("%s: the fact says %q after a call read, want %q", tc.name, f.Callers, kept)
		}
	}
}
