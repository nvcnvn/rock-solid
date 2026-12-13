package meta

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// openTapeOff has the open run record on no tape.
var openTapeOff bool

// A tape only records: the open run takes the same schedule with it as without it.
func TestTapeKeepsOpenSchedules(t *testing.T) {
	for _, seed := range []uint64{1, 2, 3, 8, 31, 753} {
		run := func() string {
			r := newOpenRun(t, seed, regPlants{}, slewedClocks)
			r.isolate = seed%2 == 1
			err := r.run()
			return fmt.Sprintf("seed %d err %v trace %x freed %d paused %d regs %d", seed, err != nil, sha256.Sum256(r.s.Trace()), r.freed, r.paused, r.regs)
		}
		openTapeOff = true
		off := run()
		openTapeOff = false
		if on := run(); on != off {
			t.Errorf("tape changes the run: off %s, on %s", off, on)
		}
	}
}

// sessionStep is session id's pseudo-inode on the open run's tape: its re-registrations, its
// owners' waits, asks and evictions, its fence and its acknowledgment.
func sessionStep(id uint64) uint64 { return 1<<63 | id }

// ownSeen is what the run last saw of a replica's ownership of its group, at the run's times:
// the term, whether its grace period runs and when it started, whether it took the sessions it
// waits on and which they are, its last ask to re-register and when the run saw it, and whether
// its leader lease held.
type ownSeen struct {
	term             uint64
	grace, listed    bool
	graceAt, askedAt core.Tick
	asked            core.Tick
	wait             []uint64
	held             bool
}

// watch records on the run's tape each change of m's ownership since the last call: its taking
// the group, its lease holding or lapsing, the sessions it waits on, each ask to re-register and
// the end of its grace period.
func (m *openRep) watch(ctx *core.Context) {
	if m.r.tape == nil {
		return
	}
	r, n, now := m.r, m.i, m.r.s.Time()
	i := slices.IndexFunc(m.sv.reg.owners, func(o ownership) bool { return o.group == m.s.group })
	if i < 0 {
		if m.seen.term != 0 {
			r.tape.Record(0, 0, n, "node %d no longer owns the group (term %d)", n, m.seen.term)
		}
		m.seen = ownSeen{}
		return
	}
	o := &m.sv.reg.owners[i]
	if o.term != m.seen.term {
		m.seen = ownSeen{term: o.term, grace: o.grace, graceAt: now}
		r.tape.Record(0, 0, n, "node %d owns the group in term %d, its grace period starts", n, o.term)
	}
	if held := m.s.raft.LeaseRead(ctx); held != m.seen.held {
		m.seen.held = held
		r.tape.Record(0, 0, n, "node %d's leader lease in term %d %s", n, o.term, leaseState(held))
	}
	if o.ask == 0 && !m.seen.listed {
		m.seen.listed = true
		r.tape.Record(0, 0, n, "node %d takes table version %d: it waits on %d sessions", n, o.fenced, len(o.wait))
	}
	if m.seen.listed {
		ids := make([]uint64, 0, len(o.wait))
		for _, w := range o.wait {
			ids = append(ids, w.id)
			if !slices.Contains(m.seen.wait, w.id) {
				r.tape.Record(sessionStep(w.id), 0, n, "node %d (term %d) waits on session %d to re-register", n, o.term, w.id)
			}
		}
		for _, id := range m.seen.wait {
			if !slices.Contains(ids, id) {
				r.tape.Record(sessionStep(id), 0, n, "node %d stops waiting on session %d", n, id)
			}
		}
		m.seen.wait = ids
	}
	if o.asked != m.seen.asked {
		m.seen.asked, m.seen.askedAt = o.asked, now
		for _, w := range o.wait {
			r.tape.Record(sessionStep(w.id), 0, n, "node %d (term %d) asks session %d to re-register", n, o.term, w.id)
		}
	}
	if m.seen.grace && !o.grace {
		r.tape.Record(0, 0, n, "node %d's grace period in term %d ends", n, o.term)
	}
	m.seen.grace = o.grace
}

func leaseState(held bool) string {
	if held {
		return "holds"
	}
	return "has lapsed"
}

// evictFacts is the failure of m's eviction of client c's session id: the owner, its grace
// period's start, its last ask to re-register and its lease, naming the session's steps and every
// replica's and c's node's from the earlier of the grace period's start and the start of c's
// re-registration in flight.
func (m *openRep) evictFacts(ctx *core.Context, c *openClient, id uint64) error {
	r := m.r
	why := "for a lease of asks to re-register"
	for _, a := range m.sv.EvictAsks() {
		if a.Session == id && a.Inode != 0 {
			why = fmt.Sprintf("for not answering its drain of inode %d", a.Inode)
		}
	}
	f := sim.Facts{Groups: []uint64{sessionStep(id)}, Nodes: []int{0, 1, 2, 3 + c.i}, From: m.seen.graceAt, To: r.s.Time()}
	if c.rsent != 0 {
		f.From = min(f.From, c.rsent)
	}
	return openFacts{fmt.Errorf("at %d the owner on node %d (term %d) evicted session %d of client %d %s: its grace period started at %d, it last asked the session to re-register at %d, its leader lease %s",
		r.s.Time(), m.i, m.seen.term, id, c.i, why, m.seen.graceAt, m.seen.askedAt, leaseState(m.s.raft.LeaseRead(ctx))), f}
}

// regName is what a re-registration of reg registers, as a step names it.
func regName(reg byte, inode uint64) string {
	if reg == RegReopen {
		return fmt.Sprintf("its open of inode %d", inode)
	}
	return "its end"
}

// answerName is a re-registration's answer err as a step names it.
func answerName(err error) string {
	if err == nil {
		return "ok"
	}
	return err.Error()
}

// openFacts is an open run's error and the facts it names.
type openFacts struct {
	error
	facts sim.Facts
}

func (e openFacts) Unwrap() error { return e.error }

// openSliced is an error whose message the steps of the run's tape its facts slice to follow.
type openSliced struct {
	error
	text string
}

func (e openSliced) Error() string { return e.text }
func (e openSliced) Unwrap() error { return e.error }

// sliced is err followed by the steps of the run's tape its facts name, a step said again at
// once, such as an owner's ask to re-register, on one line.
func (r *openRun) sliced(err error) error {
	var of openFacts
	if !errors.As(err, &of) {
		return err
	}
	b := append([]byte(err.Error()), "\nthe steps it names:"...)
	steps := r.tape.Slice(of.facts)
	for i, k := 0, 1; i < len(steps); k++ {
		n := 1
		for i+n < len(steps) && steps[i+n].What == steps[i].What {
			n++
		}
		b = fmt.Appendf(b, "\n  %d. at %d: %s", k, steps[i].At, steps[i].What)
		if n > 1 {
			b = fmt.Appendf(b, ", %d times to %d", n, steps[i+n-1].At)
		}
		i += n
	}
	return openSliced{err, string(b)}
}
