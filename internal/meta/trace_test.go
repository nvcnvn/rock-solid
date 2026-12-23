package meta

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// A server with a trace records a truncated open file's drain, run, punch and removal, and a replica
// what each Txn left of the file, in the order they happen.
func TestAPurgeOfAnOpenFileIsRecordedStepByStep(t *testing.T) {
	o := newOwner(t, regPlants{})
	o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 2, Live: []uint64{1}, Nodes: []uint32{3}})
	var got [][trace.MaxFields]uint64
	keep := func(r trace.Record) { got = append(got, r.Fields) }
	o.sv.SetTrace(keep)
	o.c.n[o.l].s.trace = keep
	o.reg(RegOpen, 1)
	o.fs.Req = &Request{Session: 1, Mount: 1, ID: 12}
	a, b := regAttr, regAttr
	b.Size, b.AllocEnd = 3, 1
	if err := o.fs.SetAttr(regFile, &a, &b, nil); err != nil {
		t.Fatal(err)
	}
	o.propose()
	o.purge()
	o.drainedAt(1, 9)
	ps := o.purge()
	o.run(ps...)
	o.reg(RegRelease, 1)
	var steps []trace.PurgeStep
	for _, f := range got {
		if f[0] != 0 && f[0] != regFile {
			t.Fatalf("a record of inode %d: %v", f[0], f)
		}
		steps = append(steps, trace.PurgeStep(f[1]))
	}
	want := []trace.PurgeStep{trace.PurgeOpen,
		trace.PurgeTxn, trace.PurgeEntry, trace.PurgeEntryHole, trace.PurgeSize, trace.PurgeAlloc,
		trace.PurgeDrain, trace.PurgeCounted, trace.PurgeRun, trace.PurgePunch, trace.PurgePunched,
		trace.PurgeTxn, trace.PurgeNoEntry, trace.PurgeClose}
	if !slices.Equal(steps, want) {
		t.Fatalf("recorded steps %v, want %v:\n%v", steps, want, got)
	}
	if x := got[1]; x[4] != 1|12<<32 {
		t.Errorf("the truncate's Txn was recorded as %v", x)
	}
	if e := got[2]; e[2] != 3 || e[3] != 1 || e[4] != 0 {
		t.Errorf("the truncate left the entry %v", e)
	}
	if c := got[7]; c[2] != 1 || c[4] != 9 {
		t.Errorf("the drain's answer was recorded as %v", c)
	}
}

// With no trace a record costs no allocation.
func TestAServerWithNoTraceRecordsForFree(t *testing.T) {
	var sv Server
	var s Shard
	p := purger{run: []runEntry{{key: mustKey(purgeOf(regFile))}}}
	s.txn.Ops = []Op{Put(p.run[0].key, nil)}
	if n := testing.AllocsPerRun(100, func() {
		sv.reg.trace.note(1, trace.PurgePunch, core.ChunkSize, 2, 3)
		sv.traceRun(&p)
		s.traceTxn(1, 0, 1)
	}); n != 0 {
		t.Fatalf("%v allocations", n)
	}
}
