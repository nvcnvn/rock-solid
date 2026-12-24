package sim

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// spent is the time a loop's passes take, none unless its machine calls Spend.
type spent struct {
	began, busy core.Tick
	kept        [][]core.Action
	done        []finished
	// stood is the loop's Now after its latest pass that is a stop to loop.Loop, and judged whether judge looked at the last one.
	stood  core.Tick
	judged bool
}

// finished is an I/O's completion a loop has yet to take, and when the I/O finished.
type finished struct {
	at core.Tick
	ev core.Event
}

// Spend makes loop l's pass take d longer. Until the pass ends the loop takes nothing that falls due after it began, and
// what it does is done at its end, as loop.Loop handles what waits in one pass and flushes once.
func (n *Node) Spend(l uint32, d core.Tick) {
	p := &n.loops[l].spent
	if p.busy <= n.s.now {
		p.began, p.busy, p.judged = n.s.now, n.s.now, false
	}
	p.busy += d
}

// Busy reports whether loop l is in a pass that Spend made longer.
func (n *Node) Busy(l uint32) bool { return n.loops[l].spent.busy > n.s.now }

// stand sets ctx.Stood as loop.Loop does for a pass that begins once a long one ended.
func (n *Node) stand(l uint32, ctx *core.Context) {
	p := &n.loops[l].spent
	if p.busy == n.s.now {
		n.judge(l, false)
	}
	ctx.Stood = max(ctx.Stood, p.stood)
}

// judge notes whether loop l's pass that just ended is a stop: core.StopAfter or more since the first timer that fell due in it,
// or since it began if a finished I/O waits.
func (n *Node) judge(l uint32, waits bool) {
	p := &n.loops[l].spent
	if p.judged {
		return
	}
	p.judged = true
	due := p.busy
	if waits {
		due = p.began
	}
	for i := range n.s.items {
		if it := &n.s.items[i]; it.kind == ChooseTimer && it.node == n.id && it.loop == l && !it.stale {
			if t, ok := n.clock.When(p.began, it.act.At); ok {
				due = min(due, max(t, p.began))
			}
		}
	}
	if p.busy-due >= core.StopAfter {
		p.stood = n.Context().Now
	}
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
		p.done = append(p.done, finished{at, ev})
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
			n.judge(uint32(l), slices.ContainsFunc(done, func(f finished) bool { return f.at <= s.now }))
			for i := range done {
				if done[i].at > s.now {
					p.done = append(p.done, done[i])
					later(done[i].at)
					continue
				}
				n.feed(uint32(l), &done[i].ev)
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
