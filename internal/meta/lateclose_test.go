package meta

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
)

// Session 1's mount starts again, and what its first start sent reaches the owner after the second
// was served: it closes, opens, re-registers and answers for nothing of the second's, whose program
// has the file open. The planted owner takes each for the second's.
func TestALateRegistrationOfAnEarlierStartCountsForNothing(t *testing.T) {
	first := chunkstore.SessionTable{Version: 1, Acked: 1, Next: 3, Live: []uint64{1, 2}, Incs: []uint64{1, 1}, Nodes: []uint32{3, 4}}
	second := first
	second.Version, second.Acked, second.Incs = 2, 2, []uint64{2, 1}
	// reopened is the file the first start had open, closed and opened again by the second.
	reopened := func(p regPlants) *owner {
		o := newOwner(t, p)
		o.table(first)
		o.inc = 1
		o.reg(RegOpen, 1)
		o.table(second)
		o.inc = 2
		o.reg(RegRelease, 1)
		o.reg(RegOpen, 1)
		return o
	}
	late := func(o *owner, reg byte) {
		o.inc = 1
		if err := o.ask(reg, 1).Err; (err == ErrFenced) == o.sv.reg.plant.anyInc {
			t.Errorf("the first start's late registration %d was answered %v", reg, err)
		}
		o.inc = 2
	}
	for _, p := range []regPlants{{}, {anyInc: true}} {
		o := reopened(p)
		o.unlink()
		late(o, RegRelease)
		if o.freed() != p.anyInc {
			t.Errorf("with %+v, a late close freed the file the mount has open: %v", p, o.freed())
		}

		for _, reg := range []byte{RegOpen, RegReopen} {
			o = reopened(p)
			o.reg(RegRelease, 1)
			late(o, reg)
			o.unlink()
			if o.freed() == p.anyInc {
				t.Errorf("with %+v, after a late registration %d the file no mount has open was freed: %v", p, reg, o.freed())
			}
		}

		o = reopened(p)
		o.unlink()
		o.failover(p)
		o.table(second)
		o.inc = 1
		o.reg(RegReclaimed, 2)
		late(o, RegReclaimed)
		if o.freed() != p.anyInc {
			t.Errorf("with %+v, a late end of a re-registration freed the file the mount has open: %v", p, o.freed())
		}

		o = reopened(p)
		o.cut(3, 3)
		if ps := o.purge(); len(ps) != 0 {
			t.Fatalf("the purger sent %v before the drain", ps)
		}
		late(o, RegDrained)
		if ran := len(o.purge()) != 0; ran != p.anyInc {
			t.Errorf("with %+v, the purge ran on a late answer to its drain: %v", p, ran)
		}
	}
}
