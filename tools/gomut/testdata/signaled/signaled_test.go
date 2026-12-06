// Package signaled is gomut's test subject for a test process that a signal from outside ends, as
// the fleet's SIGTERM to a slice's process group or the kernel's OOM killer does.
package signaled

import (
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

func TestEndedBySignal(t *testing.T) {
	seeds.Run(t, 1, 4, func(uint64) {
		syscall.Kill(os.Getpid(), syscall.SIGTERM)
		time.Sleep(time.Minute)
	})
}
