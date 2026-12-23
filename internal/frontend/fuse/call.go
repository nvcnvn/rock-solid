package fuse

import (
	"bytes"
	"errors"
	"os"
	"runtime"
	"slices"
	"strconv"
	"time"

	"github.com/nvcnvn/rock-solid/internal/fsclient"
)

// calls are the numbers of the calls that truncate a file through a descriptor, and of those that
// write to one, by architecture: write, pwrite64, writev, pwritev, pwritev2, io_submit, sendfile, splice
// and copy_file_range. Any other number tells nothing, io_uring_enter's and a 32-bit program's
// write among them.
var calls = map[string]struct{ truncate, write []int }{
	// The truncates of a 32-bit process are ftruncate and ftruncate64 as i386 and arm number them, which on
	// a 64-bit one are fchown and listxattr, or exit and shmget: neither sends a size.
	"amd64": {[]int{77, 93, 194}, []int{1, 18, 20, 40, 209, 275, 296, 326, 328}},
	"arm64": {[]int{46, 93, 194}, []int{2, 64, 66, 68, 70, 71, 76, 285, 287}},
}

// callTries is how often waitsIn looks at a thread that has sent its request and is not yet asleep,
// and callPause how long it waits between.
const (
	callTries = 20
	callPause = 50 * time.Microsecond
)

// waitsIn is the call a thread waits in for its request's answer, by its /proc/<pid>/syscall, which
// read reads: the call's number, its arguments, and the stack and program counters, both 0 for an
// io_uring's worker, which keeps the number of whatever call its maker was in.
func waitsIn(read func() ([]byte, error)) fsclient.Call {
	for range callTries {
		b, err := read()
		if err != nil {
			break
		}
		f := bytes.Fields(b)
		if len(f) == 1 && string(f[0]) == "running" {
			time.Sleep(callPause)
			continue
		}
		if len(f) != 9 || string(f[8]) == "0x0" {
			break
		}
		nr, err := strconv.Atoi(string(f[0]))
		switch c := calls[runtime.GOARCH]; {
		case err != nil:
		case slices.Contains(c.truncate, nr):
			return fsclient.CallTruncate
		case slices.Contains(c.write, nr):
			return fsclient.CallWrite
		}
		break
	}
	return fsclient.CallUnknown
}

// callOf is the call thread pid waits in (waitsIn), and keeps the first refusal of one: PID 0, which the
// kernel gives a process the mount's PID namespace can't see, and a read this process has no right to.
// A thread that has exited refuses nothing.
func (d *Daemon) callOf(pid uint32, read func() ([]byte, error)) fsclient.Call {
	refused := func(why string) {
		if d.callers == "" {
			d.callers = why
		}
	}
	if pid == 0 {
		refused("a program outside the mount's PID namespace, whose process the kernel does not name")
		return fsclient.CallUnknown
	}
	return waitsIn(func() ([]byte, error) {
		b, err := read()
		if errors.Is(err, os.ErrPermission) {
			refused(err.Error())
		}
		return b, err
	})
}

// Callers is why the daemon could not read which call a truncate came from, the first time that was so,
// and empty if it always could.
func (d *Daemon) Callers() string { return d.callers }
