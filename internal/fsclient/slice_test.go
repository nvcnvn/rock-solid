package fsclient

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A growth past a cut slices to the truncate that made the cut even when it was called before the
// write that grew the file: the truncate, the write and the writer's lapse.
func TestAGrowthSliceKeepsTheCutsTruncateCalledBeforeTheWrite(t *testing.T) {
	r := &fsRun{s: sim.New(1, sim.DefaultSettings())}
	r.hist, r.tape = sim.NewHistory(r.s, 16), sim.NewTape(r.s)
	r.tg = truncGhost{byIno: map[uint64][]*ghostWrite{}}
	const ino = 0x82
	r.s.Advance(100)
	r.tape.Record(ino, 40, 0, "client 2 on daemon 0: truncate to 40")
	tr := r.hist.Invoke(2, [sim.OpWords]uint64{sim.FileTruncate | ino<<8, 40})
	r.s.Advance(200)
	w := &ghostWrite{op: len(r.hist.Ops()), daemon: 1, ino: ino, off: 0, end: 100}
	r.tg.byIno[ino] = append(r.tg.byIno[ino], w)
	r.tape.Record(ino, 100, 1, "client 1 on daemon 1: write 100 bytes at 0")
	r.hist.Complete(r.hist.Invoke(1, [sim.OpWords]uint64{sim.FileWrite | ino<<8, 0, 100}), [sim.OpWords]uint64{0, 100})
	r.s.Advance(300)
	r.hist.Complete(tr, [sim.OpWords]uint64{})
	c := cut{at: 300, asked: 100, size: 40}
	r.s.Advance(400)
	r.tape.Record(0, 0, 1, "daemon 1's lease lapsed")
	r.s.Advance(500)
	steps := r.tape.Slice(r.grewPast(ino, 100, c))
	var what []string
	for _, st := range steps {
		what = append(what, st.What)
	}
	if len(steps) != 3 {
		t.Fatalf("the slice is %q, want the truncate, the write and the lapse", what)
	}
}

// A growth to a size two writes ended at, both called before the cut, names both writers and
// slices from the first write: either may be the one the size claims.
func TestAGrowthToASizeTwoWritesEndedAtNamesBothWriters(t *testing.T) {
	r := &fsRun{s: sim.New(1, sim.DefaultSettings())}
	r.hist, r.tape = sim.NewHistory(r.s, 16), sim.NewTape(r.s)
	r.tg = truncGhost{byIno: map[uint64][]*ghostWrite{}}
	const ino = 0x82
	for k, at := range []core.Tick{100, 200} {
		r.s.Advance(at)
		r.tg.byIno[ino] = append(r.tg.byIno[ino], &ghostWrite{op: len(r.hist.Ops()), daemon: k, ino: ino, off: 50, end: 100})
		r.tape.Record(ino, 100, k, "client %d on daemon %d: write 50 bytes at 50", k, k)
		r.hist.Complete(r.hist.Invoke(uint32(k), [sim.OpWords]uint64{sim.FileWrite | ino<<8, 50, 50}), [sim.OpWords]uint64{0, 50})
	}
	r.s.Advance(300)
	r.tape.Record(ino, 0, 1, "client 1 on daemon 1: truncate to 0")
	r.hist.Complete(r.hist.Invoke(1, [sim.OpWords]uint64{sim.FileTruncate | ino<<8, 0}), [sim.OpWords]uint64{})
	r.s.Advance(400)
	r.tape.Record(0, 0, 0, "daemon 0's lease lapsed")
	f := r.grewPast(ino, 100, cut{at: 350, asked: 300})
	if !slices.Equal(f.Nodes, []int{0, 1}) || f.From != 100 {
		t.Fatalf("the growth names daemons %v from %d, want 0 and 1 from 100", f.Nodes, f.From)
	}
	if steps := r.tape.Slice(f); len(steps) != 4 {
		t.Fatalf("the slice is %+v, want both writes, the truncate and the lapse", steps)
	}
}

// A read on a node that returns an older writer's words over its node's finished write fails the
// own-writes check, unless the kernel discarded an attribute answer the read waited for that
// showed a change (issue #185): the write's page left the cache in its fill window, another
// thread read it back old, the daemon showed a new mtime at the WRITE, and the answer carrying it
// came back after the writer's next WRITE completed, so the kernel kept the old page.
func TestOwnWritesHoldsAReadToItsNodesWriteUnlessItsAttributeAnswerWasDropped(t *testing.T) {
	for _, dropped := range []bool{false, true} {
		r := &fsRun{s: sim.New(1, sim.DefaultSettings()), clients: 2, nodeOf: []int{0, 0}, droppedReads: map[int]bool{}}
		r.hist = sim.NewHistory(r.s, 16)
		const ino, writer, older = 0x82, 5, 4
		r.s.Advance(100)
		r.hist.Complete(r.hist.Invoke(0, [sim.OpWords]uint64{sim.FileWrite | ino<<8, 0, 64, writer << 32}), [sim.OpWords]uint64{0, 64})
		r.s.Advance(200)
		read := r.hist.Invoke(1, [sim.OpWords]uint64{sim.FileRead | ino<<8, 0, 64})
		r.s.Advance(300)
		r.hist.Complete(read, [sim.OpWords]uint64{0, 64, older, 64})
		r.droppedReads[read] = dropped
		if err := r.ownWrites(); (err == nil) != dropped {
			t.Fatalf("with the read's attribute answer dropped %v, the check says %v", dropped, err)
		}
	}
}
