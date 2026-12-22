package meta

import (
	"errors"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// openFuzzer is the protocol fuzzer on the open run's owners: every 2 to 20 ms while clients act
// it sends the replica that leads a re-registration's end, RegReclaimed, naming a live session of
// the table and a term other than the leader's, at most 2 above it, as a client that re-registered
// with another owner would. Another owner's term ends no grace period: had the owner counted it, the
// session's opens would go unregistered and the owner would free its open orphan. below and above
// count the ends it sent with such a term to an owner in its grace period that still waited on the
// session they name.
type openFuzzer struct {
	r            *openRun
	rng          *core.Rand
	token        uint64
	below, above int
}

// newFuzzedOpenRun is the open run with plants p and the fuzzer on a client node of its own.
func newFuzzedOpenRun(t testing.TB, seed uint64, p regPlants) (*openRun, *openFuzzer) {
	r := newOpenRun(t, seed, p, slewedClocks)
	f := &openFuzzer{r: r, rng: r.rng.Fork()}
	r.s.AddNode(sim.DefaultClock, nil, func(n *sim.Node) {
		loop := n.Start(sim.MachineFunc(f.onEvent), nil)
		n.Call(loop, func(ctx *core.Context, acts []core.Action) []core.Action {
			return append(acts, core.Action{Kind: core.ActSetTimer, Timer: fuzzTick, At: ctx.Now + openGap})
		})
	}).Unlist()
	return r, f
}

func (f *openFuzzer) onEvent(ctx *core.Context, ev *core.Event, acts []core.Action) []core.Action {
	switch ev.Kind {
	case core.EvTimer:
		if ev.Timer == fuzzTick {
			acts = f.send(ctx, acts)
			acts = append(acts, core.Action{Kind: core.ActSetTimer, Timer: fuzzTick, At: ctx.Now + 2_000 + core.Tick(f.rng.Below(18_000))})
		}
	case core.EvNetRecv:
		if ev.Msg.Buf != core.NoBuf {
			ctx.Pool.Free(ev.Msg.Buf)
		}
	}
	return acts
}

func (f *openFuzzer) send(ctx *core.Context, acts []core.Action) []core.Action {
	r := f.r
	l := r.leader()
	if r.s.Time() >= openFor || l < 0 {
		return acts
	}
	term := r.reps[l].s.Raft().Term()
	var live []uint64
	for _, e := range r.tab.Sessions {
		if e.Fenced == 0 {
			live = append(live, e.ID)
		}
	}
	if len(live) == 0 {
		return acts
	}
	s := live[f.rng.Below(uint64(len(live)))]
	named := 1 + f.rng.Below(term+1)
	if named >= term {
		named++
	}
	for _, o := range r.reps[l].sv.reg.owners {
		if o.group == dataGroup && o.term == term && o.grace && o.waits(s) {
			if named < term {
				f.below++
			} else {
				f.above++
			}
		}
	}
	f.token++
	start := mustKey(&Key{Space: SpaceFS, Volume: 1, Inode: RootInode, Tag: InodeAttr})
	rd := Read{Start: start, End: append(start, 0), Limit: 1, Reg: RegReclaimed, Session: s, Mount: 1, Term: named}
	a := core.Action{Kind: core.ActNetSend, Peer: core.NodeID{Node: uint32(l)}}
	if err := EncodeRead(ctx.Pool, dataGroup, f.token, &rd, &a.Msg); err != nil {
		r.t.Fatal(err)
	}
	return append(acts, a)
}

// waits reports whether o's grace period still waits on session id to re-register.
func (o *ownership) waits(id uint64) bool {
	for _, w := range o.wait {
		if w.id == id {
			return true
		}
	}
	return false
}

// The open run with the protocol fuzzer: no re-registration's end that names another owner's
// term, older or newer, ends a grace period, so no owner frees an orphan a live session has open.
// Over its own seeds the fuzzer sends both to owners in their grace periods that still wait on the
// session it names.
func TestTheProtocolFuzzerEndsNoGracePeriodWithAStaleTerm(t *testing.T) {
	below, above := 0, 0
	seeds.Run(t, 1, 10, func(seed uint64) {
		r, f := newFuzzedOpenRun(t, seed, regPlants{})
		if err := r.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		below, above = below+f.below, above+f.above
	})
	if seeds.Default() && (below == 0 || above == 0) {
		t.Fatalf("the fuzzer sent owners in their grace periods %d ends of an older term and %d of a newer one", below, above)
	}
	t.Logf("the fuzzer sent owners in their grace periods %d ends of an older term and %d of a newer one", below, above)
}

// With the owner's term check removed, or letting a newer term through, the fuzzer's end ends a
// grace period early and the owner frees an orphan a live session has open; each scan's rate was
// measured over 60 seeds.
func TestAStaleTermEndingAGracePeriodFailsTheFuzzer(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	for _, p := range []struct {
		name string
		pl   regPlants
		n    int
	}{
		{"any term", regPlants{reclaimAnyTerm: true}, seeds.For(22, 60)},
		{"a newer term", regPlants{reclaimNewerTerm: true}, seeds.For(15, 60)},
	} {
		if !seeds.Catch(t, &budget, 1, p.n, func(seed uint64) (bool, error) {
			var v *sim.Violation
			r, _ := newFuzzedOpenRun(t, seed, p.pl)
			err := r.run()
			return errors.As(err, &v) && v.Name == invOrphanOpen, err
		}) {
			t.Errorf("%s: the scan broke no %q", p.name, invOrphanOpen)
		}
	}
}
