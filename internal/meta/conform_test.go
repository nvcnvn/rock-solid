package meta

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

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
// expects its check to reject some seed's registry run or purge run for.
var registryPlants = []struct {
	name string
	p    regPlants
}{
	{"unlinkOpen", regPlants{unlinkOpen: true}},
	{"releaseOnCommit", regPlants{releaseOnCommit: true}},
	{"graceByTime", regPlants{graceByTime: true}},
	{"openInGrace", regPlants{openInGrace: true}},
	{"orphanInGrace", regPlants{orphanInGrace: true}},
	{"reclaimAnyTerm", regPlants{reclaimAnyTerm: true}},
}

var runPlants = []struct {
	name string
	p    purgePlants
	over bool
}{
	{"overwriteEntry", purgePlants{}, true},
	{"truncAtChunk", purgePlants{truncAtChunk: true}, false},
	{"skipPartialBlock", purgePlants{skipPartialBlock: true}, false},
	{"progressBeforePunch", purgePlants{progressBeforePunch: true}, false},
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
