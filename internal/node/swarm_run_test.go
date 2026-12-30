package node

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

const (
	invSwarmCalls   = "each call of a process succeeds, or fails EIO once its mount left its session or a daemon died with a write of its file, a change also while a process of the mount relies on a lock of a session it left, a read or an fsync also through a handle opened since while no fsync reported that loss to it, and what it reads and finds is what the calls before it made"
	invSwarmNames   = "the calls on each name fit one order"
	invSwarmDecided = "each PG a primary has active was decided by that interval's peering on every up member's disk"
	invSwarmRejoins = "once the faults are over every disk rejoins within slow_disk_window, unless flap damping or its flickers hold it down"
	invSwarmKernel  = "each mount's kernel takes every reply"
)

const (
	// swarmSeeds are the seeds the run takes first, to go on until they showed each count of swarmCounts.short, the rarest at 7 of 48.
	swarmSeeds = 16
	// excusedShare is one in how many calls the runs together may excuse.
	excusedShare = 50
)

var (
	callsWithin = 20 * Interval
	probeWithin = 10 * Interval
)

var swarmQuiet = meta.DeadWait + 15*Interval

// The swarm run: the purge run's cluster of voters and storage nodes, its volume mounted by storage
// node 4 beside its node and by a client-only node, three processes on each mount, every one doing one
// job for the whole run. What a seed draws (swarmDraw) is fixed before the run starts, each process and
// the scheduler drawing from sources of their own, so that a fault can be left out and the seed run
// again.
type swarmRun struct {
	*purgeRun
	seed    uint64
	draw    swarmDraw
	hist    *sim.History
	mounts  []*swarmMount
	clients uint32
	// log is the log job's file, hand the hand-on job's.
	log, hand swarmLog
	files     fileJob
	cut       cutFile
	syncs     [swarmMounts * swarmProcs]syncFile
	// inos are the inodes of the files the jobs share, by name.
	inos map[string]uint64
	// started is set once the log exists, draining once the processes are to end their jobs.
	started, draining bool
	err               error
	// acked is each version a device answered a mount's chunk write OK with.
	acked map[chunkstore.ChunkVersion]bool
	// mountOf is each client's mount, also once its kernel is gone.
	mountOf map[uint32]*swarmMount
	// activeIn is the newest interval checkDecided saw each disk lead each PG active in, checkAt when it next looks.
	activeIn   map[[2]uint32]uint32
	checkAt    core.Tick
	decidedErr error
	// begun is when the faults began, next the plan's next fault, dueAt when an aimed one comes.
	begun core.Tick
	next  int
	// bad are the disks with a fault, each until when.
	bad    []*badDisk
	dueAt  core.Tick
	lastAt core.Tick
	lastK  int
	// waitedHeld is how much longer than callsWithin the run waited for calls on the PGs of a disk held down.
	waitedHeld core.Tick
	swarmCounts
}

// swarmCounts is what a run did: its calls, those excused for failing EIO, the log's locks granted,
// those granted after another mount's process held it, the log's reads checked, the lost records that left a hole in it and the reads left out as the kernel dropped an
// attribute answer, its appends let go of, the hand-on job's locks granted after another mount's, the cut job's changes and its reads checked, the names job's links made, the names job's calls placed, the file job's reads held to an earlier close,
// the commit job's fsyncs that succeeded, its reads checked against them, those of what a dead machine's had and the
// synced pages read back at the end, the chunk versions acknowledged, and each fault and each pair of faults within pairWithin that took effect.
type swarmCounts struct {
	calls, excused, locks, handed, logReads, logHoles, dropped, appends, names int
	closeReads, syncsKept, syncReads, deadReads, readBack, versions            int
	adopted, lapsed, handOns, cutMade, cutReads, links                         int
	fired                                                                      [swarmFaults]int
	pairs                                                                      [swarmFaults][swarmFaults]int
	skipped                                                                    map[int]int
}

func newSwarmRun(t testing.TB, seed uint64, d swarmDraw, plant func(w *swarmRun)) *swarmRun {
	if d.devs != nil {
		was := devicesOn
		devicesOn = d.devs
		t.Cleanup(func() { devicesOn = was })
	}
	w := &swarmRun{purgeRun: newPurgeRunOf(t, seed, purgePlants{}, d.disk), seed: seed, draw: d, lastK: -1, acked: map[chunkstore.ChunkVersion]bool{}, mountOf: map[uint32]*swarmMount{}, inos: map[string]uint64{}, activeIn: map[[2]uint32]uint32{}, swarmCounts: swarmCounts{skipped: map[int]int{}}}
	w.slowDown = true
	for _, issue := range d.skipped {
		w.skipped[issue]++
	}
	w.planted = func() {
		if plant != nil {
			plant(w)
		}
		w.checkDecided()
	}
	w.hist = sim.NewHistory(w.s, 1<<14)
	for k := range swarmMounts {
		m := &swarmMount{w: w, k: k, writing: map[core.RequestID]core.ChunkID{}}
		m.simMount = &simMount{tb: t, sch: w.s, write: m.writeState, handed: m.noteSession, replied: m.answered, flushed: m.sent}
		w.mounts = append(w.mounts, m)
	}
	n4 := w.s.Node(firstStore)
	n4.UnlistLoop(0)
	w.ns[0].wb = w.mounts[0]
	w.ns[0].nl.Mount = w.mounts[0]
	w.mounts[0].start(w.ns[0], n4, core.NodeID{Node: firstStore})
	w.boots = append(w.boots, make([]uint64, swarmMounts)...)
	sr := &storeRep{r: w.nodesRun, ctls: w.ns[1].ctls, session: true, wb: w.mounts[1]}
	w.s.AddNode(runClock, nil, sr.boot).Unlist()
	w.client = sr
	w.inv.Record(invSwarmCalls, &w.err)
	w.inv.Record(invSwarmDecided, &w.decidedErr)
	w.inv.Register(invSwarmKernel, func() error {
		return errors.Join(w.mounts[0].kernErr, w.mounts[1].kernErr)
	})
	return w
}

// newProcs is the processes of a kernel of mount m.
func (w *swarmRun) newProcs(m *swarmMount) []*swarmProc {
	var ps []*swarmProc
	for i := range swarmProcs {
		slot := m.k*swarmProcs + i
		p := &swarmProc{w: w, m: m, p: m.kern.Process(w.clients), client: w.clients, slot: slot, job: w.draw.jobs[slot], op: -1,
			rng: core.NewRand(w.seed<<16 ^ uint64(w.clients)<<8 ^ 0x9107)}
		if p.pace = swarmPaces[p.rng.Below(uint64(len(swarmPaces)))]; p.job == jobHand {
			// Each is away for long, until another lets go (handOver).
			p.pace = swarmPaces[len(swarmPaces)-1]
		} else if p.job != jobLog {
			p.pace = max(p.pace, swarmPaces[1])
		}
		w.mountOf[p.client] = m
		w.clients++
		ps = append(ps, p)
	}
	return ps
}

func (w *swarmRun) fail(err error) {
	if w.err == nil {
		w.err = fmt.Errorf("at %d: %w", w.s.Time(), err)
	}
}

// jobsRun reports whether p goes on with its job; the first process makes the log before any starts.
func (w *swarmRun) jobsRun(p *swarmProc) bool { return w.started && !p.closed }

// do has process p make call and waits for its answer.
func (w *swarmRun) do(p *swarmProc, within core.Tick, what string, call func(p *sim.Process)) error {
	call(p.p)
	p.m.drain()
	if !w.until(within, func() bool { return !p.p.Busy() }) {
		return fmt.Errorf("at %d mount %d's %s has not returned after %d s", w.s.Time(), p.m.k, what, within/1_000_000)
	}
	if p.p.Errno != 0 {
		return fmt.Errorf("at %d mount %d's %s fails with errno %d", w.s.Time(), p.m.k, what, p.p.Errno)
	}
	return nil
}

// lastOp is the last call do made, once it returned.
func (w *swarmRun) lastOp() sim.Op { ops := w.hist.Ops(); return ops[len(ops)-1] }

// makeFiles makes the files the jobs share, through the first mount.
func (w *swarmRun) makeFiles() error {
	p := w.mounts[0].procs[0]
	files := []string{swarmLogName, swarmHandName, swarmCutName}
	for i := range swarmFiles {
		files = append(files, fmt.Sprintf("%s%d", swarmFileName, i))
	}
	for i := 0; i < len(w.syncs); i += 2 {
		files = append(files, fmt.Sprintf("%s%d", swarmSyncName, i))
		w.syncs[i].ids = 1
	}
	for _, f := range files {
		err := w.do(p, setupWithin, "create of "+f, func(p *sim.Process) { p.Create(f, flagsCreate) })
		w.inos[f] = w.lastOp().Output[1]
		if err == nil && f[:1] == swarmSyncName {
			err = w.do(p, setupWithin, "write of "+f, func(p *sim.Process) { p.Write(0, wbWords(1, 0, swarmPages*sim.PageSize)) })
		}
		if err = errors.Join(err, w.do(p, setupWithin, "close of "+f, (*sim.Process).Close)); err != nil {
			return err
		}
	}
	return nil
}

// probe has each mount make, write, sync, lock and close a file, the other read it and unlink it, each
// call answered within probeWithin.
func (w *swarmRun) probe() error {
	for k, m := range w.mounts {
		p, q := m.procs[0], w.mounts[1-k].procs[0]
		name := fmt.Sprintf("p%d", k)
		for _, c := range []struct {
			p    *swarmProc
			what string
			call func(p *sim.Process)
		}{
			{p, "create", func(p *sim.Process) { p.Create(name, flagsCreate) }},
			{p, "lock", func(p *sim.Process) { p.Lock(true) }},
			{p, "write", func(p *sim.Process) { p.Write(0, wbWords(uint64(k)+1, 0, sim.PageSize)) }},
			{p, "fsync", (*sim.Process).Fsync},
			{p, "close", (*sim.Process).Close},
			{q, "open", func(p *sim.Process) { p.Open(name, flagsWrite) }},
			{q, "lock", func(p *sim.Process) { p.Lock(true) }},
			{q, "read", func(p *sim.Process) { p.Read(0, sim.PageSize) }},
			{q, "close", (*sim.Process).Close},
			{q, "unlink", func(p *sim.Process) { p.Unlink(name) }},
		} {
			if err := w.do(c.p, probeWithin, "probe's "+c.what, c.call); err != nil {
				return err
			}
			if c.what == "read" && !slices.Equal(q.p.Data, wbWords(uint64(k)+1, 0, sim.PageSize)) {
				return fmt.Errorf("at %d mount %d's probe reads %d bytes that mount %d did not write", w.s.Time(), 1-k, len(q.p.Data), k)
			}
		}
	}
	return nil
}

// inactive is the first PG the leader does not know active, once the run settled.
func (w *swarmRun) inactive() error {
	c := w.vs[w.nodesRun.leader()].h.Control()
	for _, p := range c.Table().Pools {
		for i := range p.PGs {
			pg := core.PGID{Pool: p.ID, Index: uint32(i)}
			if ld := c.Lead(pg); ld == nil || !ld.Active {
				return fmt.Errorf("at %d PG %d.%d is not active: %+v", w.s.Time(), pg.Pool, pg.Index, ld)
			}
		}
	}
	return nil
}

// active waits for every PG to be active: a failed disk whose minute of normal heartbeats ends once the run settled rejoins, and its PGs peer again.
func (w *swarmRun) active() error {
	w.until(callsWithin, func() bool { return w.inactive() == nil })
	return w.inactive()
}

// downDisk is the first disk the leader has down, but for one it holds down by design (heldDown).
func (w *swarmRun) downDisk() error {
	l := w.nodesRun.leader()
	if l < 0 {
		return fmt.Errorf("at %d no voter leads", w.s.Time())
	}
	c := w.vs[l].h.Control()
	for _, d := range c.Disks() {
		if !d.Up && !heldDown(c.Detector(), d.ID) {
			st, down := c.Detector().Down(d.ID)
			return fmt.Errorf("at %d disk %d is still down, its faults long over: %+v, by the detector %t: %+v", w.s.Time(), d.ID, d, down, st)
		}
	}
	return nil
}

// rejoined waits for every disk to be up, slow_disk_window and two heartbeats at most, as the run is quiet by now. waitsNormal takes the minute's start
// from the detector, so a detector that moves that start on passes it.
func (w *swarmRun) rejoined() error {
	w.until(chunkstore.SlowDiskWindow+2*Interval, func() bool { return w.downDisk() == nil })
	return w.downDisk()
}

// run plays the seed's run and checks every invariant again at its end: what comes once the run settled can break one too.
func (w *swarmRun) run() error {
	err := w.play()
	return errors.Join(err, w.inv.Check())
}

// play returns what no invariant of the run records; a nil return leaves those to run's check.
func (w *swarmRun) play() error {
	if err := w.volumes(); err != nil {
		return err
	}
	if !w.until(setupWithin, func() bool { return w.mounts[0].held && w.mounts[1].held }) {
		return fmt.Errorf("at %d a mount is not ready: %q, %q", w.s.Time(), w.mounts[0].g.Waiting(), w.mounts[1].g.Waiting())
	}
	if err := w.makeFiles(); err != nil {
		return err
	}
	w.started, w.begun = true, w.s.Time()
	failed := func() bool { return w.err != nil }
	w.until(swarmFor, func() bool { w.mend(false); w.strike(); return failed() })
	w.until(swarmQuiet, func() bool { return failed() || w.mend(true) })
	for i := range w.cuts {
		w.cuts[i].healAt = 0
	}
	w.until(swarmQuiet, failed)
	w.draining = true
	ended := func() bool { return failed() || w.drained() }
	from := w.s.Time()
	w.until(chunkstore.DegradedRefillAfter+2*callsWithin, func() bool { return ended() || w.overdue(from) })
	w.waitedHeld = max(w.s.Time(), from+callsWithin) - from - callsWithin
	if !ended() {
		w.fail(errors.New("a call had not returned 20 s after the faults' quiet time"))
	}
	if failed() || w.settle() != nil {
		return nil
	}
	w.versions = len(w.acked)
	if err := unheld(w.acked, w.whole); err != nil {
		return fmt.Errorf("%s: %w", invWbHeld, err)
	}
	// One that fails may leave its process with a file open.
	for _, check := range []func() error{w.active, w.probe, w.closeToOpen, w.readSynced, w.readCut} {
		if err := check(); err != nil {
			return err
		}
	}
	if !w.until(purgeWithin, w.purged) {
		return fmt.Errorf("at %d a purge entry is left", w.s.Time())
	}
	if err := w.rejoined(); err != nil {
		return fmt.Errorf("%s: %w", invSwarmRejoins, err)
	}
	placed, err := w.namesChecked()
	w.names = placed
	for _, m := range w.mounts {
		w.adopted, w.lapsed = w.adopted+m.adoptions, w.lapsed+m.lapsed
	}
	if err != nil {
		return fmt.Errorf("%s: %w", invSwarmNames, err)
	}
	return nil
}

func (w *swarmRun) drained() bool {
	for _, m := range w.mounts {
		for _, p := range m.procs {
			if !p.closed || p.p.Busy() {
				return false
			}
		}
	}
	return true
}

// add adds o's counts to c's.
func (c *swarmCounts) add(o *swarmCounts) {
	for i, n := range o.each() {
		*c.each()[i].n += *n.n
	}
	for i := range o.fired {
		c.fired[i] += o.fired[i]
		for j := range o.pairs[i] {
			c.pairs[i][j] += o.pairs[i][j]
		}
	}
	for k, n := range o.skipped {
		c.skipped[k] += n
	}
}

type namedCount struct {
	name string
	n    *int
}

// each is c's plain counts by name.
func (c *swarmCounts) each() []namedCount {
	return []namedCount{{"calls", &c.calls}, {"excused", &c.excused}, {"locks", &c.locks}, {"handed", &c.handed},
		{"logReads", &c.logReads}, {"logHoles", &c.logHoles}, {"dropped", &c.dropped}, {"appends", &c.appends}, {"names", &c.names}, {"closeReads", &c.closeReads},
		{"syncsKept", &c.syncsKept}, {"syncReads", &c.syncReads}, {"deadReads", &c.deadReads}, {"readBack", &c.readBack}, {"versions", &c.versions}, {"adopted", &c.adopted}, {"lapsed", &c.lapsed}, {"handOns", &c.handOns}, {"cutMade", &c.cutMade}, {"cutReads", &c.cutReads}, {"links", &c.links}}
}

// short names what no run of the counts showed: a fault kind or a check that never took effect.
func (c *swarmCounts) short() []string {
	var s []string
	for _, n := range c.each() {
		// The kernel drops an attribute answer only as calls race on one file, and a hole takes a kill within a few ms.
		if *n.n == 0 && n.name != "dropped" && n.name != "logHoles" {
			s = append(s, n.name)
		}
	}
	pairs := 0
	for k, n := range c.fired {
		if n == 0 {
			s = append(s, faultNames[k])
		}
		for _, n := range c.pairs[k] {
			pairs += n
		}
	}
	if pairs == 0 {
		s = append(s, "two faults within 3 s")
	}
	return s
}

// The whole cluster, drawn anew by each seed (drawSwarm), keeps every invariant of its processes' calls,
// and over the seeds each fault, job and check took effect, with few calls excused.
func TestTheSwarmRunKeepsItsInvariants(t *testing.T) {
	plant := flaggedPlant(t)
	all, hollow := swarmCounts{skipped: map[int]int{}}, 0
	run := func(seed uint64) {
		w := newSwarmRun(t, seed, drawSwarm(seed), plant)
		err := w.run()
		t.Logf("seed %d ended at %d after %d steps: %+v", seed, w.s.Time(), w.s.Steps(), w.swarmCounts)
		if err != nil {
			if *swarmReduce {
				t.Logf("seed %d still fails so with\n%v", seed, reduceSwarm(t, seed, plant, err))
			}
			t.Fatalf("seed %d: %s\n%v\n%v", seed, openBugsString(), &w.draw, err)
		}
		if all.add(&w.swarmCounts); w.excused*2 > w.calls {
			hollow++
		}
	}
	seeds.Run(t, 0, swarmSeeds, run)
	met := plant != nil || seeds.Meet(t, swarmSeeds, seeds.For(7, 48), func() bool { return len(all.short()) == 0 }, run)
	t.Logf("in all: %+v", all)
	if !seeds.Default() || plant != nil || t.Failed() {
		return
	}
	if !met {
		t.Errorf("over the seeds no run showed %v", all.short())
	}
	if n := all.excused; n*excusedShare > all.calls || hollow > 0 {
		t.Errorf("%d of %d calls were excused, and most of a run's in %d runs", n, all.calls, hollow)
	}
}
