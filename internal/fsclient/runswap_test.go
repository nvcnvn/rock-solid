package fsclient

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// swapRun is processes of both mounts that save one shared name as an editor does, each by a new file
// renamed over it, while one process at a time takes the name away, by an unlink or a rename.
type swapRun struct {
	// perMount is how many swappers each mount has.
	perMount int
	swapRng  *core.Rand
	swapN    int
	// name is the shared name, turn how many takes of it began, taking whether one is in flight, and there
	// whether a save sent after the last take was answered: the name then holds a file until the next take.
	name          string
	turn          int
	taking, there bool
	// swapped counts the calls by their errno, and raced the takes during which a save was answered.
	swapped map[string]int
	raced   int
	saved   bool
}

// swapper is a process of a swapRun.
type swapper struct {
	d    *daemon
	pid  uint32
	busy bool
	// made is the new file it has yet to rename over the shared name, "" for none.
	made string
	wake core.Tick
}

// swapGap is the most time between two of a swapper's calls.
const swapGap = core.Tick(4_000)

func (d *daemon) startSwappers() {
	for range d.r.perMount - len(d.swappers) {
		d.swappers = append(d.swappers, &swapper{pid: uint32(2000 + len(d.swappers))})
	}
	for _, sw := range d.swappers {
		sw.d = d
		d.n.AddActor(d.loop, sw)
	}
}

func (sw *swapper) calls() bool { return sw.d.injects() && sw.d.r.rooted && !sw.busy }

func (sw *swapper) Ready() bool { return sw.calls() && sw.d.n.Context().Now >= sw.wake }

func (sw *swapper) Wake() (core.Tick, bool) { return sw.wake, sw.calls() }

func (sw *swapper) Next(ctx *core.Context, acts []core.Action) []core.Action {
	return sw.d.pass(ctx, acts, func() {
		r, m := sw.d.r, sw.d.mount
		sw.wake, sw.busy = ctx.Now+core.Tick(r.swapRng.Below(uint64(swapGap))), true
		if r.name == "" {
			r.freshName()
		}
		r.swapN++
		own := fmt.Sprintf("own%d", r.swapN)
		switch {
		case sw.made != "":
			from, name, turn, quiet := sw.made, r.name, r.turn, !r.taking
			sw.made = ""
			m.Rename(from, name, sw.pid, func(errno int32) {
				sw.done("save", from, errno)
				if errno == 0 && name == r.name {
					r.saved = r.saved || r.taking
					r.there = r.there || quiet && turn == r.turn
				}
			})
		case r.there && r.swapRng.Chance(1, 2):
			r.turn, r.taking, r.there, r.saved = r.turn+1, true, false, false
			taken := func(call string) func(errno int32) {
				return func(errno int32) {
					sw.done(call, r.name, errno)
					r.taking = false
					if r.saved {
						r.raced++
					}
					if errno != 0 {
						// It may still apply, so what the name holds is not known.
						r.freshName()
					}
				}
			}
			if r.swapRng.Chance(1, 2) {
				m.Unlink(r.name, sw.pid, taken("unlink"))
			} else {
				m.Rename(r.name, own, sw.pid, taken("rename away"))
			}
		default:
			m.Make(own, sw.pid, func(errno int32) {
				if sw.done("make", own, errno); errno == 0 {
					sw.made = own
				}
			})
		}
	})
}

func (r *fsRun) freshName() {
	r.swapN++
	r.name, r.there = fmt.Sprintf("shared%d", r.swapN), false
}

// done takes a call's errno: every name a swapper gives a call holds a file throughout, but for a fault's EIO.
func (sw *swapper) done(call, name string, errno int32) {
	r := sw.d.r
	sw.busy = false
	r.swapped[fmt.Sprint(call, " errno ", errno)]++
	if errno != 0 && errno != int32(EIO) && r.errnoErr == nil {
		r.errnoErr = fmt.Errorf("on daemon %d, process %d's %s of %q, a name that held a file all the time, failed with errno %d", sw.d.k, sw.pid, call, name, errno)
	}
}

// A name that some node saves over again and again always holds a file, so an unlink or a rename of it by
// another node never fails, whatever moment a daemon stops at or its session is lost.
func TestTheMountsAdoptionRunNeverMissesANameOthersSaveOver(t *testing.T) {
	calls, raced := map[string]int{}, 0
	run := func(seed uint64) {
		r := newFSRun(t, seed, plants{})
		r.adopting, r.perMount = true, 3
		r.swapRng, r.swapped = core.NewRand(seed), calls
		if err := r.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		raced += r.raced
	}
	seeds.Run(t, 1, 5, run)
	met := seeds.Meet(t, 6, 15, func() bool { return raced >= 50 }, run)
	t.Logf("%v, %d takes during a save", calls, raced)
	if !met {
		t.Fatalf("%d takes of the name during a save of it in the run's seeds", raced)
	}
}
