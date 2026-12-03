package looptest

import (
	"runtime"
	"testing"
	"weak"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A restart leaves nothing holding the stopped process's pool, so a seeded test that restarts its
// process every few dozen operations holds one process's memory, not one per restart.
func TestARestartReleasesTheStoppedProcess(t *testing.T) {
	nm := newNodeMetas(t)
	stopped := weak.Make(nm.sd.Pool().(*sim.Pool))
	nm.sd.Crash(core.NewRand(1))
	nm.start(nil)
	runtime.GC()
	if stopped.Value() != nil {
		t.Fatal("the stopped process's pool is still reachable after a restart")
	}
}
