package meta

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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

// group records a step of the control plane.
func (f *purgeTrace) group(step trace.PurgeStep, session, version uint64) {
	if f != nil {
		f.on(0)(trace.Record{Sim: true, Name: trace.OutPurge, Fields: [trace.MaxFields]uint64{0, uint64(step), session, version}})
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
			m.s.trace = r.conform.on(uint32(i))
			m.sv.SetTrace(m.s.trace)
		}
	}
	for _, e := range r.tab.Sessions {
		r.conform.group(trace.PurgeBegins, e.ID, 0)
	}
}

// A trace is of the conformFiles files the run did most on, as the purge model's state grows with
// its files, and is cut at conformRecords records: what a run's first ones show is a behavior, or
// not, whatever follows.
const (
	conformFiles   = 3
	conformRecords = 2000
)

// write keeps the trace for scripts/conform.sh.
func (f *purgeTrace) write(t *testing.T, name string) {
	t.Helper()
	dir := os.Getenv("CONFORM_DIR")
	if dir == "" {
		return
	}
	steps := map[uint64]int{}
	var files []uint64
	for _, r := range f.recs {
		if ino := r.Fields[0]; ino != 0 {
			if steps[ino]++; steps[ino] == 1 {
				files = append(files, ino)
			}
		}
	}
	slices.SortStableFunc(files, func(a, b uint64) int { return cmp.Compare(steps[b], steps[a]) })
	files = append(files[:min(conformFiles, len(files))], 0)
	var b []byte
	var txn *trace.Record
	n := 0
	for i := range f.recs {
		r := &f.recs[i]
		if n >= conformRecords || !slices.Contains(files, r.Fields[0]) {
			continue
		}
		// A Txn on none of the files is no step of them: its record waits for one of a file.
		if r.Name == trace.OutPurge && trace.PurgeStep(r.Fields[1]) == trace.PurgeTxn {
			txn = r
			continue
		}
		if txn != nil && r.Name == trace.OutPurge && r.Fields[0] != 0 {
			b = append(txn.Append(b), '\n')
		}
		txn = nil
		b = append(r.Append(b), '\n')
		n++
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

// registryPlants are the rules of the purge model whose loss scripts/conform.sh plants purge expects its
// check to reject some seed's registry run for.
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

// Keeps, for scripts/conform.sh plants purge, the registry run's trace under each plant.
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
	})
}
