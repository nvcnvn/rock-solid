package sim

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// spent is the time a loop's passes take, none unless its machine calls Spend.
type spent struct {
	began, busy core.Tick
	kept        [][]core.Action
	done        []core.Event
	// stood is the loop's Now after its latest pass of core.StopAfter or more with work waiting, a stop to loop.Loop.
	stood core.Tick
}

// Spend makes loop l's pass take d longer. Until the pass ends the loop takes nothing that falls due after it began, and
// what it does is done at its end, as loop.Loop handles what waits in one pass and flushes once.
func (n *Node) Spend(l uint32, d core.Tick) {
	p := &n.loops[l].spent
	if p.busy <= n.s.now {
		p.began, p.busy = n.s.now, n.s.now
	}
	p.busy += d
}

// Busy reports whether loop l is in a pass that Spend made longer.
func (n *Node) Busy(l uint32) bool { return n.loops[l].spent.busy > n.s.now }

// stand sets ctx.Stood as loop.Loop does for a pass that begins once a long one ended.
func (p *spent) stand(now core.Tick, ctx *core.Context) {
	if p.busy == now && p.busy-p.began >= core.StopAfter {
		p.stood = ctx.Now
	}
	ctx.Stood = max(ctx.Stood, p.stood)
}

// blocked reports whether loop l is in a pass begun earlier, and tells later when that ends.
func (n *Node) blocked(l uint32, later func(core.Tick)) bool {
	if int(l) >= len(n.loops) {
		return false
	}
	p := &n.loops[l].spent
	if p.busy <= n.s.now || p.began == n.s.now {
		return false
	}
	later(p.busy)
	return true
}

// finish hands loop l an I/O's completion at the time it finished, or at its pass's end if that is later.
func (n *Node) finish(l uint32, at core.Tick, ev core.Event) {
	if p := &n.loops[l].spent; p.busy > n.s.now && at > n.s.now {
		p.done = append(p.done, ev)
		return
	}
	n.s.now = max(n.s.now, at)
	n.feed(l, &ev)
}

// emit does what loop l's pass asks, at the pass's end.
func (n *Node) emit(l uint32, acts []core.Action) {
	if p := &n.loops[l].spent; p.busy > n.s.now {
		p.kept = append(p.kept, slices.Clone(acts))
		return
	}
	n.absorb(l, acts)
}

// flush does what the passes that ended asked and hands their loops the I/O that finished meanwhile, and tells later when the
// others end.
func (s *Scheduler) flush(later func(core.Tick)) {
	for _, n := range s.nodes {
		for l := range n.loops {
			p := &n.loops[l].spent
			if len(p.kept)+len(p.done) == 0 || n.paused {
				continue
			}
			if p.busy > s.now {
				later(p.busy)
				continue
			}
			kept, done := p.kept, p.done
			p.kept, p.done = nil, nil
			for _, acts := range kept {
				n.absorb(uint32(l), acts)
			}
			for i := range done {
				n.feed(uint32(l), &done[i])
			}
			if p.busy > s.now {
				later(p.busy)
			}
		}
	}
}

// owes reports whether a pass of n still has something to do at its end.
func (n *Node) owes() bool {
	return slices.ContainsFunc(n.loops, func(l loop) bool { return len(l.spent.kept)+len(l.spent.done) > 0 })
}
