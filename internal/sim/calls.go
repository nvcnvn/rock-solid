package sim

import (
	"fmt"
	"strings"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// Calls is a run's registry of its open calls: each request a client sent whose answer the run
// waits for. Safety invariants pass a run that hangs, so a run opens each call as it sends it,
// answers it as its answer arrives and forgets the calls of a client that crashed or gave up; once
// its faults stop and a quiet period as long as every bound it relies on has run, Unanswered
// reports every call still open that was sent by a cut-off: the time its faults stopped, or its
// end less that quiet period, which checks the calls it sent once the faults stopped too. It fails
// a run that had no such call to judge.
type Calls struct {
	open []openCall
	// Drop plants a lost answer: the Drop-th answer, counted from 1, leaves its call open for good,
	// though the client sends the call again under its ID and that is answered.
	Drop    int
	answers int
	// first is when the first sent of the calls answered since the last ForgetAll was sent, if judged.
	first  core.Tick
	judged bool
}

type openCall struct {
	id   uint64
	what string
	at   core.Tick
	lost bool
}

// Open records call id, what it asks, sent at at; opening an open id again keeps its first send.
func (c *Calls) Open(id uint64, what string, at core.Tick) {
	if c.index(id) < 0 {
		c.open = append(c.open, openCall{id: id, what: what, at: at})
	}
}

// Answer closes call id, if open: a second answer to one call is the protocol's to judge, not liveness's.
func (c *Calls) Answer(id uint64) {
	i := c.index(id)
	if i < 0 || c.open[i].lost {
		return
	}
	if c.answers++; c.answers == c.Drop {
		c.open[i].lost = true
		return
	}
	if at := c.open[i].at; !c.judged || at < c.first {
		c.first, c.judged = at, true
	}
	c.open = append(c.open[:i], c.open[i+1:]...)
}

// Answers is how many answers closed a call, so that a run made again can drop its last.
func (c *Calls) Answers() int { return c.answers }

// Forget closes call id unanswered, for a client that crashed or gave up on it.
func (c *Calls) Forget(id uint64) {
	if i := c.index(id); i >= 0 {
		c.open = append(c.open[:i], c.open[i+1:]...)
	}
}

// ForgetAll closes every open call unanswered, for a run whose one client crashed.
func (c *Calls) ForgetAll() { c.open, c.judged = c.open[:0], false }

// Len is the calls open.
func (c *Calls) Len() int { return len(c.open) }

// Unanswered reports the calls opened at or before cutoff that are still open, or that none was opened
// by then and answered since the last ForgetAll.
func (c *Calls) Unanswered(cutoff core.Tick) error {
	var b strings.Builder
	n := 0
	for _, o := range c.open {
		if o.at > cutoff {
			continue
		}
		if n++; n <= 8 {
			b.WriteString(fmt.Sprintf(" %s %d sent at %v;", o.what, o.id, o.at))
		}
	}
	if n == 0 && (!c.judged || c.first > cutoff) {
		return fmt.Errorf("the run had no call sent by %v to judge", cutoff)
	}
	if n == 0 {
		return nil
	}
	return fmt.Errorf("%d calls sent by %v still unanswered after the quiet period:%s", n, cutoff, b.String())
}

func (c *Calls) index(id uint64) int {
	for i, o := range c.open {
		if o.id == id {
			return i
		}
	}
	return -1
}
