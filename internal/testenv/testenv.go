// Package testenv lets a test go without something the machine should provide: a skip on a
// developer's machine, a failure under CI, whose jobs provide what their tests need.
package testenv

import (
	"os"
	"testing"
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
