package chunkstore

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// rep3 at min_live 2, the #116 shape with a member in maintenance standing for the second clean copy: disk d in
// maintenance and disk b down, W1 lands on the primary a alone, OK, as a member in maintenance counts toward
// min_live. b returns listing the chunk, which a alone holds clean beside d's maintenance, so the hold does not
// stop W2, which a logs and b does not. a goes down and b, primary, peers with d still in maintenance: it keeps
// W1, which it lists, and drops W2, which a holds above W1. Once every disk is back, W1, acknowledged, must read.
// noRecovery stands for a recovery backlog that has not reached b yet; it is lifted once every disk is back.
// writeOnLister, the rule before #116, lets W2 through, and W1 reads unfound (the model's neg-write-on-lister-maint).
func TestALoneCleanCopyBesideMaintenanceKeepsAnAcknowledgedWriteAtMinLiveTwo(t *testing.T) {
	t.Parallel()
	for _, plant := range []bool{false, true} {
		rp, got, w1 := loneCleanBesideMaint(t, plant)
		if ok := rp.Status == StatusOK && bytes.Equal(got, w1); ok == plant {
			t.Fatalf("writeOnLister %v: W1, acknowledged, read back status %d with every disk back", plant, rp.Status)
		}
	}
}

func loneCleanBesideMaint(t *testing.T, writeOnLister bool) (Response, []byte, []byte) {
	r := newSoleRun(t, 3, 2, 3)
	c := r.c
	plantAll(c, func(p *replicaPlants) { p.writeOnLister = writeOnLister })
	ch := chunkIn(pg0, 1, 0)
	c.until(c.write(pg0, ch, 0, bytes.Repeat([]byte{0x11}, core.BlockSize)))
	c.settle()
	ms := r.members()
	a, b, d := ms[0].Disk, ms[1].Disk, ms[2].Disk
	r.lose(d)
	r.a.maint = map[uint32]bool{d: true}
	r.publish()
	r.tick(2_000_000)
	r.lose(b)
	r.publish()
	w1 := bytes.Repeat([]byte{0x22}, core.BlockSize)
	if rp, ok := r.answered(c.write(pg0, ch, 0, w1), 20_000_000); !ok || rp.Status != StatusOK {
		t.Fatalf("W1 answered %+v, %v", rp, ok)
	}
	plantAll(c, func(p *replicaPlants) { p.noRecovery = true })
	r.back(b)
	r.publish()
	r.tick(5_000_000)
	if got := c.listed(c.node(b), ch); got.ListedIn == 0 {
		t.Fatalf("disk %d back holds %+v, not listing the chunk", b, got)
	}
	an, bn := uint32(c.node(a)), uint32(c.node(b))
	c.s.Partition(an, bn, true)
	c.write(pg0, ch, core.BlockSize, bytes.Repeat([]byte{0x33}, core.BlockSize))
	c.runFor(5_000)
	r.a.edits = append(r.a.edits, Edit{PG: pg0, Disks: []uint32{b, d, a}})
	r.lose(a)
	r.publish()
	r.tick(5_000_000)
	r.back(a)
	delete(r.a.maint, d)
	r.back(d)
	plantAll(c, func(p *replicaPlants) { p.noRecovery = false })
	r.publish()
	r.tick(20_000_000)
	rp, got := r.read(ch)
	return rp, got, w1
}
