package fuse

import (
	"errors"
	"fmt"
	"runtime"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fsclient"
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
		pid   uint32
		want  fsclient.Call
	}{
		{"a write", []string{line(c.write[0], "0x7f01")}, 9, fsclient.CallWrite},
		{"an ftruncate", []string{line(c.truncate[0], "0x7f01")}, 9, fsclient.CallTruncate},
		{"not yet asleep", []string{"running\n", "running\n", line(c.write[0], "0x7f01")}, 9, fsclient.CallWrite},
		{"never asleep", []string{"running\n"}, 9, fsclient.CallUnknown},
		{"an io_uring's worker", []string{line(c.truncate[0], "0x0")}, 9, fsclient.CallUnknown},
		{"io_uring_enter", []string{line(426, "0x7f01")}, 9, fsclient.CallUnknown},
		{"in no call", []string{"-1 0x7ffd1000 0x7f01\n"}, 9, fsclient.CallUnknown},
		{"no process", []string{line(c.write[0], "0x7f01")}, 0, fsclient.CallUnknown},
		{"unreadable", nil, 9, fsclient.CallUnknown},
	} {
		i := 0
		if got := waitsIn(tc.pid, func() ([]byte, error) {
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
