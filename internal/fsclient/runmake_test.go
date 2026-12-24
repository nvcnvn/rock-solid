package fsclient

import (
	"fmt"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// maker is a process that makes a file or a symlink under a name nobody else uses, then unlinks it, over and
// over: only a fault's EIO may fail either call, as any other errno answers one done before.
type maker struct {
	d          *daemon
	pid        uint32
	busy, made bool
	name       string
	wake       core.Tick
}

// making is a run's makers: how many processes of each mount, makeRng their source of waits, makeN how
// many names they took, and made their calls' errnos. gone, where set, holds the names they unlinked (see lateRun).
type making struct {
	makers  int
	makeRng *core.Rand
	makeN   int
	made    map[string]int
	gone    map[string]bool
}

// makeGap is the most time between two of a maker's calls.
const makeGap = core.Tick(20_000)

// start has d's loop run it and its makers, those of the mount it adopted first.
func (d *daemon) start() {
	d.n.AddActor(d.loop, d)
	for range d.r.makers - len(d.makers) {
		d.makers = append(d.makers, &maker{pid: uint32(1000 + len(d.makers))})
	}
	for _, mk := range d.makers {
		mk.d = d
		d.n.AddActor(d.loop, mk)
	}
	d.startSwappers()
}

// makes reports whether mk is to make its next call: an adopting daemon is ready before the volume's
// root is there when its predecessor stopped that early.
func (mk *maker) makes() bool { return mk.d.injects() && mk.d.r.rooted && !mk.busy }

func (mk *maker) Ready() bool {
	return mk.makes() && mk.d.n.Context().Now >= mk.wake
}

func (mk *maker) Wake() (core.Tick, bool) { return mk.wake, mk.makes() }

func (mk *maker) Next(ctx *core.Context, acts []core.Action) []core.Action {
	return mk.d.pass(ctx, acts, func() {
		r := mk.d.r
		mk.wake = ctx.Now + core.Tick(r.makeRng.Below(uint64(makeGap)))
		mk.busy = true
		if mk.made {
			mk.d.mount.Unlink(mk.name, mk.pid, func(errno int32) { mk.done("unlink", errno) })
			return
		}
		r.makeN++
		mk.name = fmt.Sprintf("made%d", r.makeN)
		if r.makeN%2 == 0 {
			target := strings.Repeat("x", 1+r.makeN*977%SymlinkMax)
			mk.d.mount.Symlink(target, mk.name, mk.pid, func(errno int32) { mk.done("symlink", errno) })
			return
		}
		mk.d.mount.Make(mk.name, mk.pid, func(errno int32) { mk.done("exclusive create", errno) })
	})
}

func (mk *maker) done(call string, errno int32) {
	r := mk.d.r
	r.made[call+fmt.Sprint(" errno ", errno)]++
	if errno != 0 && errno != int32(EIO) && r.errnoErr == nil {
		r.errnoErr = fmt.Errorf("on daemon %d, process %d's %s of %q, a name of its own, failed with errno %d", mk.d.k, mk.pid, call, mk.name, errno)
	}
	if r.gone != nil && call == "unlink" && errno == 0 {
		r.gone[mk.name] = true
	}
	mk.busy, mk.made = false, !mk.made && errno == 0
}

// A file's name is made and unlinked once whatever moment its daemon stops at, its session is lost,
// its node is cut off or its owner moves: no process is told that a name of its own exists, or is gone.
func TestTheMountsAdoptionRunMakesEachNameOnce(t *testing.T) {
	calls := map[string]int{}
	seeds.Run(t, 1, 10, func(seed uint64) {
		r := newFSRun(t, seed, plants{})
		r.adopting, r.makers, r.writeBack = true, 4, seed%2 == 0
		r.makeRng, r.made = core.NewRand(seed), calls
		if err := r.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
	t.Logf("%v", calls)
}
