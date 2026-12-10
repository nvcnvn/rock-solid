// Package testenv lets a test go without something the machine should provide: a skip on a
// developer's machine, a failure under CI, whose jobs provide what their tests need.
package testenv

import (
	"os"
	"syscall"
	"testing"
	"time"
)

// Skip skips t, saying what the machine lacks, or fails it when CI is "true".
func Skip(t testing.TB, format string, args ...any) {
	t.Helper()
	if os.Getenv("CI") == "true" {
		t.Fatalf(format+" (CI=true: the job must provide it)", args...)
		return
	}
	t.Skipf(format, args...)
}

// CPUTime is the CPU time the process has used, user and system.
func CPUTime(t testing.TB) time.Duration {
	t.Helper()
	var u syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &u); err != nil {
		t.Fatal(err)
	}
	return time.Duration(u.Utime.Nano() + u.Stime.Nano())
}
