package meta

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// purgeTrace keeps the records of a run's servers, shards, clients and control plane, in the order they were made.
type purgeTrace struct {
	now  func() core.Tick
	recs []trace.Record
}

// on is what records the steps of a node, nil when the run keeps none.
func (f *purgeTrace) on(node uint32) func(trace.Record) {
	if f == nil {
		return nil
	}
	return func(r trace.Record) {
		r.Node, r.Tick = node, f.now()
		f.recs = append(f.recs, r)
	}
}

// note records a step of the run itself: its control plane's, its network's and its writes'.
func (f *purgeTrace) note(ino uint64, step trace.PurgeStep, a, b, c uint64) {
	if f != nil {
		f.on(0)(trace.Record{Sim: true, Name: trace.OutPurge, Fields: [trace.MaxFields]uint64{ino, uint64(step), a, b, c}})
	}
}

// file records a client's step on a file.
func (f *purgeTrace) file(ino, session uint64, step trace.FileStep) {
	if f != nil {
		f.on(0)(trace.Record{Name: trace.OutFile, Fields: [trace.MaxFields]uint64{ino, session, uint64(step)}})
	}
}

// trace has the run record its steps, its nodes already started too.
func (r *openRun) trace() {
	r.conform = &purgeTrace{now: r.s.Time}
	for i, m := range r.reps {
		if m.s != nil {
			m.s.SetTrace(r.conform.on(uint32(i)))
			m.sv.SetTrace(r.conform.on(uint32(i)))
		}
	}
	for _, e := range r.tab.Sessions {
		r.conform.note(0, trace.PurgeBegins, e.ID, 0, 0)
	}
}

func (r *purgeRun) trace() {
	r.conform = &purgeTrace{now: r.s.Time}
	for i, m := range r.reps {
		if m.s != nil {
			m.s.SetTrace(r.conform.on(uint32(i)))
			m.sv.SetTrace(r.conform.on(uint32(i)))
		}
	}
}

// write keeps the trace for scripts/conform.sh.
func (f *purgeTrace) write(t *testing.T, name string) {
	t.Helper()
	dir := os.Getenv("CONFORM_DIR")
	if dir == "" {
		return
	}
	var b []byte
	for i := range f.recs {
		b = append(f.recs[i].Append(b), '\n')
	}
	if err := os.WriteFile(filepath.Join(dir, name+".trace"), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// The registry's run: opens, releases and unlinks by clients that crash, whose sessions are fenced,
// and an owner that fails over.
func TestConformPurgeRegistry(t *testing.T) {
	seeds.Run(t, 1, 2, func(seed uint64) {
		r := newOpenRun(t, seed, regPlants{}, slewedClocks)
		r.trace()
		if err := r.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		r.conform.write(t, fmt.Sprintf("purge-registry-%d", seed))
	})
}

// The registry's run where a create's Txn registers the open of the file it makes.
func TestConformPurgeCreates(t *testing.T) {
	seeds.Run(t, 1, 2, func(seed uint64) {
		r := newOpenRun(t, seed, regPlants{}, slewedClocks)
		r.carries = true
		r.trace()
		if err := r.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		r.conform.write(t, fmt.Sprintf("purge-creates-%d", seed))
	})
}

// The purge run: writes, truncates and unlinks, a purger whose leader fails over and whose punches land
// late, and chunk stores that restart.
func TestConformPurgeRun(t *testing.T) {
	seeds.Run(t, 1, 2, func(seed uint64) {
		r := newPurgeRun(t, seed, purgePlants{}, false, slewedClocks)
		r.trace()
		if err := r.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		r.conform.write(t, fmt.Sprintf("purge-run-%d", seed))
	})
}

// registryPlants and runPlants are the rules of the purge model whose loss scripts/conform.sh plants purge
// expects its check to reject some seed's registry run or purge run for; purgeScripts has the rest.
var registryPlants = []struct {
	name string
	p    regPlants
}{
	{"unlinkOpen", regPlants{unlinkOpen: true}},
	{"graceByTime", regPlants{graceByTime: true}},
	{"openInGrace", regPlants{openInGrace: true}},
}

var runPlants = []struct {
	name string
	p    purgePlants
	over bool
}{
	{"overwriteEntry", purgePlants{}, true},
	{"truncAtChunk", purgePlants{truncAtChunk: true}, false},
	{"skipPartialBlock", purgePlants{skipPartialBlock: true}, false},
	{"uncheckedRemoval", purgePlants{uncheckedRemoval: true}, false},
	{"noTerm", purgePlants{noTerm: true}, false},
}

// Keeps, for scripts/conform.sh plants purge, the two runs' traces under each plant.
func TestPurgePlantsKeepTraces(t *testing.T) {
	if os.Getenv("CONFORM_DIR") == "" {
		t.Skip("only scripts/conform.sh reads its traces")
	}
	seeds.Run(t, 1, 1, func(seed uint64) {
		for _, c := range registryPlants {
			r := newOpenRun(t, seed, c.p, slewedClocks)
			r.trace()
			_ = r.run() // A plant may break an invariant of the run: its trace ends there.
			r.conform.write(t, fmt.Sprintf("purge-plant-%s-%d", c.name, seed))
		}
		for _, c := range runPlants {
			r := newPurgeRun(t, seed, c.p, c.over, slewedClocks)
			r.trace()
			_ = r.run()
			r.conform.write(t, fmt.Sprintf("purge-plant-%s-%d", c.name, seed))
		}
	})
}

// purgeScripts are short runs of the files' owner and its purger which each depend on the rule they are named
// for: random seeds seldom reach the state where it matters.
var purgeScripts = []struct {
	name  string
	plant regPlants
	purge purgePlants
	run   func(o *owner, p regPlants)
}{
	{"releaseOnCommit", regPlants{releaseOnCommit: true}, purgePlants{}, func(o *owner, _ regPlants) {
		o.begin()
		o.open(2)
		o.unlink()
		o.conform.note(0, trace.PurgeFences, 2, 2, 0)
		o.table(chunkstore.SessionTable{Version: 2, Acked: 1, Next: 3, Live: []uint64{1}})
		o.table(chunkstore.SessionTable{Version: 2, Acked: 2, Next: 3, Live: []uint64{1}})
	}},
	{"orphanInGrace", regPlants{orphanInGrace: true}, purgePlants{}, func(o *owner, p regPlants) {
		o.begin()
		o.open(1)
		o.unlink()
		o.failover(p)
		o.table(twoLive)
		o.reg(RegReclaimed, 2)
		o.resume(1)
	}},
	{"reclaimAnyTerm", regPlants{reclaimAnyTerm: true}, purgePlants{}, func(o *owner, p regPlants) {
		o.begin()
		o.open(1)
		o.unlink()
		old := o.c.n[o.l].s.raft.Term()
		o.failover(p)
		o.table(twoLive)
		o.reg(RegReclaimed, 2)
		o.term = old
		o.ask(RegReclaimed, 1)
		o.term = 0
		o.resume(1)
	}},
	{"progressBeforePunch", regPlants{}, purgePlants{progressBeforePunch: true}, func(o *owner, _ regPlants) {
		o.sv.every = 1
		const end = 2*core.ChunkSize + 1
		a := o.file
		o.file.AllocEnd = 3
		o.setAttr(&a)
		o.conform.note(regFile, trace.PurgeWrote, end, 0, 0)
		a = o.file
		o.file.Size = end
		o.setAttr(&a)
		o.unlink()
		o.purges(8, func(PurgePunch) bool { return false })
	}},
	// Of three files the second has a chunk no disk serves at first: the purger records how far it got, leaves it
	// between the others, and frees it once the disk is back.
	{"removeLeft", regPlants{}, purgePlants{removeLeft: true}, func(o *owner, _ regPlants) {
		o.sv.window = 1
		for _, ino := range []uint64{regFile - 1, regFile + 1} {
			a := Attr{Mode: ModeFile | 0o644, Nlink: 1, AllocEnd: 1}
			if err := o.fs.Create(RootInode, RootInode, fmt.Appendf(nil, "f%d", ino), ino, &a, nil, 1); err != nil {
				o.t.Fatal(err)
			}
			o.propose()
			o.conform.note(ino, trace.PurgeWrote, 10, 0, 0)
			b := a
			b.Size = 10
			o.setAttrOf(ino, &a, &b)
			o.setAttrOf(ino, &b, &Attr{Mode: a.Mode, Nlink: 1})
		}
		const end = 2*core.ChunkSize + 1
		a := o.file
		o.file.AllocEnd = 3
		o.setAttr(&a)
		o.conform.note(regFile, trace.PurgeWrote, end, 0, 0)
		a = o.file
		o.file.Size = end
		o.setAttr(&a)
		o.unlink()
		o.purges(8, func(p PurgePunch) bool { return p.Inode == regFile && p.Index == 1 })
		o.sv.PurgeAgain(o.c.n[o.l].s.group)
		o.purges(8, func(PurgePunch) bool { return false })
	}},
	{"forgetsWaiter", regPlants{forgetsWaiter: true}, purgePlants{}, func(o *owner, _ regPlants) {
		o.begin()
		o.open(1)
		o.open(2)
		a := o.file
		o.file.AllocEnd = 0
		if err := o.fs.Truncate(regFile, &a, &o.file, nil); err != nil {
			o.t.Fatal(err)
		}
		o.propose()
		ps := o.purge()
		o.close(1)
		o.later(PurgeIdle)
		ps = append(ps, o.purge()...)
		o.open(1)
		o.later(PurgeIdle)
		if ps = append(ps, o.purge()...); len(ps) == 0 {
			o.drained(2)
		}
		o.run(ps...)
		o.close(1)
		o.close(2)
		o.unlink()
	}},
	// Three mounts close the file while its drain waits for them, and open it again. The owner drops the first from the
	// drain at its answer, the second at a pass of the purger, and the third at an answer that comes after its new open.
	{"noDrain", regPlants{}, purgePlants{noDrain: true}, func(o *owner, _ regPlants) {
		o.begin()
		o.conform.note(0, trace.PurgeBegins, 3, 0, 0)
		o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 4, Live: []uint64{1, 2, 3}, Nodes: []uint32{3, 4, 5}})
		for s := range uint64(3) {
			o.open(s + 1)
		}
		o.cut(0, 3)
		o.file.AllocEnd = 0
		o.pass()
		o.close(1)
		o.answers(1, o.draining())
		o.reg(RegDrained, 1)
		o.open(1)
		o.close(2)
		o.pass()
		o.open(2)
		o.close(3)
		o.answers(3, o.draining())
		o.open(3)
		o.reg(RegDrained, 3)
		o.unlink()
		o.pass()
		o.pass()
		for s := range uint64(3) {
			o.close(s + 1)
		}
	}},
	// A mount answers the drain of an owner that failed before it registered its open with the next, which drains anew.
	{"drainInGrace", regPlants{drainInGrace: true}, purgePlants{}, func(o *owner, p regPlants) {
		o.begin()
		o.open(1)
		o.cut(0, 3)
		o.file.AllocEnd = 0
		o.pass()
		old := o.draining()
		o.failover(p)
		o.table(twoLive)
		o.answers(1, old)
		o.conform.file(regFile, 1, trace.FileDrained)
		o.pass()
		o.reg(RegReclaimed, 2)
		o.reg(RegReopen, 1)
		o.reg(RegReclaimed, 1)
		o.pass()
		if o.pendingPurge() != nil {
			o.answers(1, o.draining())
			o.reg(RegDrained, 1)
			o.conform.file(regFile, 1, trace.FileDrained)
		}
		o.unlink()
		o.pass()
		o.pass()
		o.close(1)
	}},
}

// draining is the last drain begun, as FileDrain names it.
func (o *owner) draining() uint64 { return o.c.n[o.l].s.raft.Term() | o.sv.reg.lastDrain<<32 }

// answers has session send its answer to drain.
func (o *owner) answers(session, drain uint64) {
	o.conform.on(0)(trace.Record{Name: trace.OutFile, Fields: [trace.MaxFields]uint64{regFile, session, uint64(trace.FileDrain), drain}})
}

// pass is a pass of the purger, whose punches all succeed.
func (o *owner) pass() {
	for _, p := range o.purge() {
		o.sv.Punched(p.Token, true)
	}
	o.step(func(*core.Context, *Output) {})
}

// purges has the purger run n times, every punch answered but one stuck reports, which its host gives up.
func (o *owner) purges(n int, stuck func(PurgePunch) bool) {
	for range n {
		var ps []PurgePunch
		for range 2 {
			o.step(func(ctx *core.Context, out *Output) { _, ps = o.sv.Purge(ctx, o.c.n[o.l].s, out, nil, ps) })
		}
		for _, p := range ps {
			if stuck(p) {
				o.sv.PunchLeft(p.Token, LeftUnfound)
			} else {
				o.sv.Punched(p.Token, true)
			}
		}
	}
}

var twoLive = chunkstore.SessionTable{Version: 1, Acked: 1, Next: 3, Live: []uint64{1, 2}, Nodes: []uint32{3, 4}}

// begin starts sessions 1 and 2.
func (o *owner) begin() {
	for id := range uint64(2) {
		o.conform.note(0, trace.PurgeBegins, id+1, 0, 0)
	}
	o.table(twoLive)
}

// setAttr gives the file, which had old, what o.file has.
func (o *owner) setAttr(old *Attr) { o.setAttrOf(regFile, old, &o.file) }

func (o *owner) setAttrOf(ino uint64, old, a *Attr) {
	if err := o.fs.SetAttr(ino, old, a, nil); err != nil {
		o.t.Fatal(err)
	}
	o.propose()
}

func (o *owner) open(session uint64) {
	o.conform.file(regFile, session, trace.FileOpening)
	o.reg(RegOpen, session)
	o.conform.file(regFile, session, trace.FileOpened)
}

// resume has session, which has the file open, re-register with a new owner, and release it.
func (o *owner) resume(session uint64) {
	o.reg(RegReopen, session)
	o.reg(RegReclaimed, session)
	o.close(session)
}

func (o *owner) close(session uint64) {
	o.conform.file(regFile, session, trace.FileReleased)
	o.reg(RegRelease, session)
}

// drained has session answer the newest drain, and hear the owner's reply.
func (o *owner) drained(session uint64) {
	o.conform.on(0)(trace.Record{Name: trace.OutFile, Fields: [trace.MaxFields]uint64{regFile, session, uint64(trace.FileDrain), o.c.n[o.l].s.raft.Term() | o.sv.reg.lastDrain<<32}})
	o.reg(RegDrained, session)
	o.conform.file(regFile, session, trace.FileDrained)
}

// The scripted runs, whose traces conform.sh checks and, as purge-plant-<name>-scripted, expects rejected
// once the rule is taken out.
func TestConformScriptedPurge(t *testing.T) {
	for _, c := range purgeScripts {
		for _, planted := range []bool{false, true} {
			name, p, pp := "purge-scripted-"+c.name, regPlants{}, purgePlants{}
			if planted {
				name, p, pp = "purge-plant-"+c.name+"-scripted", c.plant, c.purge
			}
			f := &purgeTrace{}
			o := newOwnerOf(t, p, Attr{Mode: ModeFile | 0o644, Nlink: 1, AllocEnd: 1}, f)
			o.sv.pplant = pp
			c.run(o, p)
			if !slices.ContainsFunc(f.recs, func(r trace.Record) bool { return trace.PurgeStep(r.Fields[1]) == trace.PurgeGone }) {
				t.Fatalf("%s: the file was not freed", name)
			}
			if !planted || os.Getenv("CONFORM_PLANTS") != "" {
				f.write(t, name)
			}
		}
	}
}
