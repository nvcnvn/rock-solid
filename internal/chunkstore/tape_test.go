package chunkstore

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// factsError is an invariant's error and the facts it names, for the steps of the run's tape it
// slices to.
type factsError struct {
	error
	facts sim.Facts
}

func (e factsError) Unwrap() error { return e.error }

// tapeOn has c record its run on a tape: the scheduler's faults, the protocol steps each
// replica's trace notes, each table's changed PG intervals and each write the client hears
// acknowledged. A chunk's step is on the chunk's hash at its version, a node's on no chunk.
func (c *rcluster) tapeOn() {
	if tapesOff {
		return
	}
	c.tape, c.orders, c.rounds = sim.NewTape(c.s), map[core.RequestID]uint64{}, map[fetchKey]*fetchRound{}
	c.s.RecordFaults(c.tape)
	c.cl.facts = c.requestFacts
	heard := c.cl.heard
	c.cl.heard = func(id core.RequestID, v uint64) {
		if heard != nil {
			heard(id, v)
		}
		c.tape.Record(c.orders[id], v, int(c.client.Node), "the client hears write %d acknowledged as %s", id, ver(v))
	}
}

// ver is version v as interval.sequence.
func ver(v uint64) string { return fmt.Sprintf("%d.%d", v>>32, uint32(v)) }

// noteSteps records the protocol steps of node d's pass that its trace notes.
func (c *rcluster) noteSteps(d int, notes []trace.Record) {
	if c.activated == nil {
		c.activated, c.persisted = map[pgInterval]bool{}, map[pgInterval][]uint32{}
	}
	for _, n := range notes {
		at := pgInterval{core.PGID{Pool: core.PoolID(n.Fields[0] >> 32), Index: uint32(n.Fields[0])}, uint32(n.Fields[1])}
		switch n.Name {
		case trace.OutActivate:
			c.activated[at] = true
		case trace.OutPersisted:
			c.persisted[at] = append(c.persisted[at], uint32(n.Fields[2]))
		}
	}
	if c.tape == nil {
		return
	}
	t, disk := c.tape, c.reps[d].cfg.Disk
	for _, n := range notes {
		f := n.Fields
		switch n.Name {
		case trace.OutOrder:
			c.orders[core.RequestID(f[0])] = f[1]
			t.Record(f[1], f[2], d, "disk %d orders write %d as %s", disk, f[0], ver(f[2]))
		case trace.OutLogged:
			t.Record(f[0], f[1], d, "disk %d logs %s", disk, ver(f[1]))
		case trace.OutCommitted:
			t.Record(f[0], f[1], d, "disk %d answers the client %s", disk, ver(f[1]))
		case trace.OutAccepted:
			t.Record(f[0], f[1], d, "disk %d takes member write %s", disk, ver(f[1]))
		case trace.OutMemberFail:
			t.Record(f[0], f[1], d, "disk %d fails member write %s (reason %d, recover %d, unready %d)", disk, ver(f[1]), f[2], f[3], f[4])
		case trace.OutFail:
			t.Record(f[0], f[1], d, "disk %d fails its versions from %s", disk, ver(f[1]))
		case trace.OutRecovering:
			t.Record(f[0], f[3], d, "disk %d recovers %s from disk %d in interval %d", disk, ver(f[3]), f[1], f[2])
		case trace.OutRecovered:
			t.Record(f[0], f[1], d, "disk %d recovered %s from disk %d in interval %d", disk, ver(f[1]), f[2], f[3])
		case trace.OutReplyChunk:
			for _, v := range slices.Compact([]uint64{f[2], f[3]}) {
				t.Record(f[1], v, d, "disk %d hears disk %d hold %s whole, log %s, list %d", disk, f[0], ver(f[2]), ver(f[3]), f[4])
			}
		case trace.OutReplyDoubt:
			t.Record(f[1], f[2], d, "disk %d hears disk %d hold %s in doubt", disk, f[0], ver(f[2]))
		case trace.OutKept:
			t.Record(f[0], f[1], d, "disk %d's decision keeps %s", disk, ver(f[1]))
		case trace.OutListed:
			t.Record(f[1], f[2], d, "disk %d's decision has disk %d list %s", disk, f[0], ver(f[2]))
		case trace.OutDecide:
			t.Record(pgStep(f[0]), 0, d, "disk %d decides interval %d of PG %d", disk, f[1], uint32(f[0]))
		case trace.OutBaseAsk, trace.OutBaseAnswer, trace.OutBaseEnd:
			c.noteFetch(d, n)
		case trace.OutFormat:
			t.Record(0, 0, d, "node %d formats its disk as disk %d", d, f[0])
		case trace.OutActivate:
			t.Record(pgStep(f[0]), 0, d, "disk %d activates interval %d of PG %d", disk, f[1], uint32(f[0]))
		}
	}
}

// fetchKey names a base fetch: the node and its boot that fetch, the chunk's hash, version and block.
type fetchKey struct {
	node, boot            int
	chunk, version, block uint64
}

// fetchRound is what a base fetch did so far, and the disk it asked last.
type fetchRound struct {
	did   string
	asked uint64
}

// noteFetch records base fetch note n of node d's, one step per fetch once it ends, so a slice
// shows each round of asks in one line.
func (c *rcluster) noteFetch(d int, n trace.Record) {
	f := n.Fields
	k := fetchKey{d, c.boots[d], f[0], f[1], f[2]}
	r := c.rounds[k]
	if r == nil {
		r = &fetchRound{}
		c.rounds[k] = r
	}
	switch n.Name {
	case trace.OutBaseAsk:
		r.did += fmt.Sprintf("; asks disk %d", f[3])
		r.asked = f[3]
	case trace.OutBaseAnswer:
		if from := c.ids[f[3]]; uint64(from) != r.asked {
			r.did += fmt.Sprintf(", disk %d's", from)
		}
		r.did += " " + statusNames[f[4]]
	case trace.OutBaseEnd:
		end := [...]string{"no copy, the read fails", "no copy, lists it lost", "takes the copy"}[f[3]]
		c.tape.Record(f[0], f[1], d, "disk %d fetches block %d at %s%s; %s", c.reps[d].cfg.Disk, f[2], ver(f[1]), r.did, end)
		delete(c.rounds, k)
	}
}

// statusNames are the answers' statuses as a step names them.
var statusNames = [...]string{StatusOK: "ok", StatusNoSpace: "no space", StatusRefused: "refused", StatusMismatch: "mismatch",
	StatusMissing: "missing", StatusUnfound: "unfound", StatusStale: "stale", StatusDeleted: "deleted"}

// pgStep is the tape's inode of the PG whose trace field is pg: no chunk hash is that small and
// that high. A table's step on it is at size 1, a decision's and an activation's at 0.
func pgStep(pg uint64) uint64 { return 1<<61 | pg }

// intervalAt is when the table that started pg's interval was published, or the last table's
// time if the tape holds none: what a decision of the interval heard came after it.
func (c *rcluster) intervalAt(pg core.PGID) core.Tick {
	if c.tape != nil {
		for i := len(c.tape.Steps) - 1; i >= 0; i-- {
			if st := c.tape.Steps[i]; st.Inode == pgStep(pgField(pg)) && st.Size == 1 {
				return st.At
			}
		}
	}
	return c.tabled
}

// noteTableSteps records each PG interval table next starts, as a step of the PG.
func (c *rcluster) noteTableSteps(next *Table) {
	if c.tape == nil {
		return
	}
	c.tabled = c.s.Time()
	for _, p := range next.Pools {
		for i, e := range p.PGs {
			pg := core.PGID{Pool: p.ID, Index: uint32(i)}
			if _, old := c.table.entry(pg); old != nil && old.Interval == e.Interval {
				continue
			}
			var ms []string
			for _, m := range e.Members {
				s := fmt.Sprintf("disk %d", m.Disk)
				if m.Mark != MarkUp {
					s += " down"
				}
				if m.Leaving {
					s += " leaving"
				}
				ms = append(ms, s)
			}
			c.tape.Record(pgStep(pgField(pg)), 1, -1, "table %d: PG %d interval %d, members %s", next.Epoch, i, e.Interval, strings.Join(ms, ", "))
		}
	}
}

// facts is what a failure about versions vs of chunk ch and the given disks names: from the
// first step of one of vs but version 0, which every chunk holds from its start, or the last table
// if none, to now, with the steps of ch's PG. A zero ch names only the disks and the PGs they are
// members of, from the last table.
func (c *rcluster) facts(ch core.ChunkID, vs []uint64, disks ...uint32) sim.Facts {
	var h uint64
	if ch != (core.ChunkID{}) {
		h = ch.Hash()
	}
	return c.factsOn(h, vs, disks...)
}

// requestFacts is what a failure about client request id answered at versions vs names: the
// facts of the chunk a primary ordered it in, if one did.
func (c *rcluster) requestFacts(id core.RequestID, vs ...uint64) sim.Facts {
	return c.factsOn(c.orders[id], vs)
}

// factsOn is facts of the chunk whose hash is h, none for 0.
func (c *rcluster) factsOn(h uint64, vs []uint64, disks ...uint32) sim.Facts {
	f := sim.Facts{Sizes: vs, From: c.tabled, To: c.s.Time()}
	for _, p := range c.table.Pools {
		for i, e := range p.PGs {
			pg := core.PGID{Pool: p.ID, Index: uint32(i)}
			if h != 0 && pg.Index == core.PGIndexOf(h, uint32(len(p.PGs))) ||
				h == 0 && slices.ContainsFunc(e.Members, func(m Member) bool { return slices.Contains(disks, m.Disk) }) {
				f.Groups = append(f.Groups, pgStep(pgField(pg)))
			}
		}
	}
	if h != 0 {
		f.Inode = h
		if c.tape != nil {
			if i := slices.IndexFunc(c.tape.Steps, func(st sim.Step) bool { return st.Inode == f.Inode && st.Size != 0 && slices.Contains(vs, st.Size) }); i >= 0 {
				f.From = c.tape.Steps[i].At
			}
		}
	}
	for _, d := range disks {
		if n := c.node(d); n >= 0 && !slices.Contains(f.Nodes, n) {
			f.Nodes = append(f.Nodes, n)
		}
	}
	return f
}

// versions is the versions of ch from lo to hi the tape holds a step of.
func (c *rcluster) versions(ch core.ChunkID, lo, hi uint64) []uint64 {
	var vs []uint64
	if c.tape == nil {
		return []uint64{lo, hi}
	}
	for _, st := range c.tape.Steps {
		if st.Inode == ch.Hash() && st.Size >= lo && st.Size <= hi && !slices.Contains(vs, st.Size) {
			vs = append(vs, st.Size)
		}
	}
	return vs
}

// slotChecks is each serving replica's CheckSlots result, a line a disk: a member holding other data under a version
// has so far always been a slot one map still refers to after the log freed it.
func (c *rcluster) slotChecks() string {
	var b strings.Builder
	for n, rep := range c.reps {
		if rep == nil || !rep.Store().Serving() {
			continue
		}
		res := "ok"
		if err := rep.Store().CheckSlots(); err != nil {
			res = err.Error()
		}
		fmt.Fprintf(&b, "\n  disk %d slots: %s", c.ids[n], res)
	}
	return b.String()
}

// dumpOnPanic, deferred, logs panicDump when a machine panics, then panics again.
func (c *rcluster) dumpOnPanic() {
	if p := recover(); p != nil {
		c.t.Logf("%s", c.panicDump(p))
		panic(p)
	}
}

// panicDump is panic p followed by each serving replica's slot check and the steps of every PG of the last table.
func (c *rcluster) panicDump(p any) string {
	return c.sliced(factsf(c.facts(core.ChunkID{}, nil, c.ids...), "panic: %v%s", p, c.slotChecks())).Error()
}

// factsf is fmt.Errorf's error naming facts f.
func factsf(f sim.Facts, format string, a ...any) error {
	return factsError{fmt.Errorf(format, a...), f}
}

// slicedError is an error whose message the steps of the run's tape its facts slice to follow.
type slicedError struct {
	error
	text string
}

func (e slicedError) Error() string { return e.text }
func (e slicedError) Unwrap() error { return e.error }

// sliced is err followed by the steps of the run's tape that the facts it names slice to.
func (c *rcluster) sliced(err error) error { return slicedOn(c.tape, err, nil) }

// slicedOn is err followed by the steps of tape tp that the facts it names slice to, or else
// those of facts dflt, if set.
func slicedOn(tp *sim.Tape, err error, dflt *sim.Facts) error {
	var fe factsError
	if errors.As(err, &fe) {
		dflt = &fe.facts
	}
	if tp == nil || err == nil || dflt == nil {
		return err
	}
	b := []byte(err.Error())
	b = append(b, "\nthe steps it names:"...)
	steps := tp.Slice(*dflt)
	if len(steps) == 0 {
		b = append(b, " (no recorded step matches)"...)
	}
	steps = slices.CompactFunc(steps, func(a, b sim.Step) bool { return a.At == b.At && a.What == b.What })
	var nums []int
	for i, k := 0, 1; i < len(steps); k++ {
		if n := repeats(steps, i); n > 0 {
			b = fmt.Appendf(b, "\n  %d. at %d", k, steps[i].At)
			if steps[i+n-1].At != steps[i].At {
				b = fmt.Appendf(b, " to %d", steps[i+n-1].At)
			}
			b = append(b, ": "...)
			if n == 1 {
				b = fmt.Appendf(b, "step %d again", nums[i-1])
			} else {
				b = fmt.Appendf(b, "steps %d to %d again", nums[i-n], nums[i-1])
			}
			nums = append(nums, nums[i-n:i]...)
			i += n
			continue
		}
		b = fmt.Appendf(b, "\n  %d. at %d: %s", k, steps[i].At, steps[i].What)
		nums = append(nums, k)
		i++
	}
	return slicedError{err, string(b)}
}

// repeats is how many steps from i say, step for step, what as many steps before i say, at most
// 8, or 0 when none do.
func repeats(steps []sim.Step, i int) int {
	for n := min(i, len(steps)-i, 8); n > 0; n-- {
		if slices.EqualFunc(steps[i-n:i], steps[i:i+n], func(a, b sim.Step) bool { return a.What == b.What }) {
			return n
		}
	}
	return 0
}

// unsettledError is the failure of a run whose cluster did not settle, naming the PGs whose
// primary neither leads its interval active nor asks for the next, or whose ask is open: every PG
// when none is, as when messages never stop.
func (c *rcluster) unsettledError() error {
	var pgs, all []core.PGID
	for pi := range c.table.Pools {
		p := &c.table.Pools[pi]
		for i := range p.PGs {
			pg := core.PGID{Pool: p.ID, Index: uint32(i)}
			all = append(all, pg)
			if !c.pgActive(p, i) || c.askOpenOf(func(o core.PGID) bool { return o == pg }) {
				pgs = append(pgs, pg)
			}
		}
	}
	if pgs == nil {
		pgs = all
	}
	var disks []uint32
	for _, pg := range pgs {
		if _, e := c.table.entry(pg); e != nil {
			disks = append(disks, memberDisks(e.Members)...)
		}
	}
	f := c.facts(core.ChunkID{}, nil, disks...)
	f.Groups = nil
	for _, pg := range pgs {
		f.Groups = append(f.Groups, pgStep(pgField(pg)))
	}
	return c.sliced(factsf(f, "the cluster did not settle: PGs %v", pgs))
}

// memberDisks is the disks of members ms.
func memberDisks(ms []Member) []uint32 {
	var ds []uint32
	for _, m := range ms {
		ds = append(ds, m.Disk)
	}
	return ds
}

// keptAt is the versions of the kept writes to block b of ch.
func (r *primaryRun) keptAt(ch core.ChunkID, b uint16) []uint64 {
	var vs []uint64
	for id, op := range r.ops {
		first, last := spanOf(op.off, op.n)
		if v, ok := r.keptVersion(id); ok && op.c == ch && first <= b && b <= last {
			vs = append(vs, v)
		}
	}
	return vs
}

// A failure naming two members' different data under one version, and a machine's panic, carry each member's slot check.
func TestDataAndPanicFailuresCarrySlotChecks(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	c.tapeOn()
	ch := chunkIn(pg0, 4, 0)
	r := &primaryRun{c: c, acked: map[blockVersion][]byte{}, errs: map[string]error{}}
	k := blockVersion{ch, 0, 1}
	r.sameData(k, []byte{1}, c.ids[0])
	r.sameData(k, []byte{2}, c.ids[1])
	got := []string{r.errs[invOneVersion].Error(), c.panicDump("the log refused a chunk slot")}
	for _, msg := range got {
		for _, d := range c.ids {
			if want := fmt.Sprintf("disk %d slots: ok", d); !strings.Contains(msg, want) {
				t.Errorf("%q lacks %q", msg, want)
			}
		}
	}
}
