package chunkstore

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// imageAfterLoss is rep2 with no restart and no move: Y reaches the primary alone as the interval ends, so the next peering
// drops it and has the primary list the chunk while its image is X. The other member's disk dies before the primary recovers
// its own entry and is declared lost, and the peering after that decides with the primary as X's one holder.
func imageAfterLoss(t *testing.T, plant func(*replicaPlants)) (Response, []byte) {
	r := newSoleRun(t, 2, 2, 5)
	c := r.c
	ch := chunkIn(pg0, 1, 0)
	id := c.write(pg0, ch, 0, bytes.Repeat([]byte{0x11}, core.BlockSize))
	c.until(id)
	c.settle()
	if plant != nil {
		plantAll(c, plant)
	}
	ms := r.members()
	p, m := ms[0].Disk, ms[1].Disk
	pn, mn := uint32(c.node(p)), uint32(c.node(m))
	r.recovery(false)
	c.s.Partition(pn, mn, true)
	c.write(pg0, ch, core.BlockSize, bytes.Repeat([]byte{0x22}, core.BlockSize))
	c.runFor(5_000)
	_, e := c.table.entry(pg0)
	r.a.asks = []PGInterval{{pg0, e.Interval}}
	r.publish()
	c.s.Heal(pn, mn)
	r.tick(5_000_000)
	if l := c.listed(c.node(p), ch); l.Listed == 0 || l.Version != l.Listed {
		t.Fatalf("primary %+v: the shape needs it listing X for its dropped Y", l)
	}
	r.lose(m)
	r.tick(DegradedRefillAfter + 2_000_000)
	r.declare(t, m)
	r.tick(5_000_000)
	r.recovery(true)
	r.tick(60_000_000)
	return r.read(ch)
}

func TestAPrimaryListingOnlyItsDroppedWriteServesPastADiskLoss(t *testing.T) {
	t.Parallel()
	if rp, data := imageAfterLoss(t, nil); rp.Status != StatusOK || len(data) == 0 || data[0] != 0x11 {
		t.Fatalf("X read %+v %x", rp, data)
	}
}

// With forgetImage the next decision takes the primary's listing for a copy it lacks, and X, whole on the primary, is unfound.
func TestForgetImageLeavesTheChunkUnfound(t *testing.T) {
	t.Parallel()
	if rp, _ := imageAfterLoss(t, func(p *replicaPlants) { p.forgetImage = true }); rp.Status != StatusUnfound {
		t.Fatalf("X read %+v", rp)
	}
}

// rep2 with min_live 1: X lands on the other member while the primary is down, so when it returns it lists nothing of the
// chunk yet lacks X. Its decision carries no image of X: its copy is not the version kept.
func TestAPrimaryLackingTheKeptVersionCarriesNoImage(t *testing.T) {
	t.Parallel()
	r := newSoleRun(t, 2, 1, 2)
	c := r.c
	ch := chunkIn(pg0, 1, 0)
	ms := r.members()
	p := ms[0].Disk
	r.recovery(false)
	r.lose(p)
	r.tick(3_000_000)
	id := c.write(pg0, ch, 0, bytes.Repeat([]byte{0x11}, core.BlockSize))
	rp, ok := r.answered(id, 5_000_000)
	if !ok || rp.Status != StatusOK {
		t.Fatalf("X with the primary down: %+v", rp)
	}
	r.back(p)
	r.tick(5_000_000)
	n := c.node(p)
	i := c.reps[n].lead(pg0)
	if i < 0 || !c.reps[n].leads[i].active {
		t.Fatalf("disk %d does not lead pg0 after it came back: members %v", p, r.members())
	}
	if x, _ := c.reps[n].Store().Index().Chunk(testPool, ch); x.Whole == rp.Version {
		t.Fatalf("primary %+v: the shape needs it lacking X", x)
	}
	if v, ok := c.reps[n].imaged(pg0, ch); ok && v == rp.Version {
		t.Fatalf("the primary lacks %#x of %v but carries it as its image", rp.Version, ch)
	}
}

// A primary's image goes once an interval names another primary while its disk is an up member: it took that primary's
// writes, so its last decision is no longer what it holds.
func TestAnUpMemberUnderAnotherPrimaryCarriesNoImage(t *testing.T) {
	t.Parallel()
	r := newSoleRun(t, 2, 2, 3)
	c := r.c
	ch := chunkIn(pg0, 1, 0)
	id := c.write(pg0, ch, 0, bytes.Repeat([]byte{0x11}, core.BlockSize))
	c.until(id)
	c.settle()
	_, e := c.table.entry(pg0)
	r.a.asks = []PGInterval{{pg0, e.Interval}}
	r.tick(5_000_000)
	ms := r.members()
	p, m := ms[0].Disk, ms[1].Disk
	n := c.node(p)
	if _, ok := c.reps[n].imaged(pg0, ch); !ok {
		t.Fatalf("the shape needs disk %d carrying an image of %v", p, ch)
	}
	r.a.edits = []Edit{{PG: pg0, Disks: []uint32{m, p}}}
	r.tick(5_000_000)
	if ms := r.members(); ms[0].Disk != m || ms[1].Disk != p || ms[1].Mark != MarkUp {
		t.Fatalf("members %v: the shape needs disk %d primary and disk %d an up member", ms, m, p)
	}
	if v, ok := c.reps[n].imaged(pg0, ch); ok {
		t.Fatalf("disk %d, an up member under disk %d, carries an image of %v at %#x", p, m, ch, v)
	}
}

// rep2, min_live 2: v1 and then v2 are acknowledged on both members; v3 reaches the primary alone and the member crashes with
// v2's block rotted, so it reports v2 in doubt over v1. The next peering keeps v2: the primary drops its own gated v3 and
// lists the chunk under the image flag, holding v2 whole, the member lists it for v2. Before recovery an edit puts the member
// first, both up. The old primary, listed only for its own dropped write and holding v2 whole, is v2's source.
func TestAnEditMovingTheLeadOffAnImageKeepsItsChunkFound(t *testing.T) {
	t.Parallel()
	geo, err := disklog.GeometryFor(diskBytes)
	if err != nil {
		t.Fatal(err)
	}
	r := seededSoleRunOn(t, 1, 2, 3, sim.DefaultSettings(), geo, nil)
	c := r.c
	ch := chunkIn(pg0, 1, 0)
	c.until(c.write(pg0, ch, 0, bytes.Repeat([]byte{0x11}, core.BlockSize)))
	c.settle()
	id := c.write(pg0, ch, 0, bytes.Repeat([]byte{0x22}, core.BlockSize))
	if rp, ok := r.answered(id, 10_000_000); !ok || rp.Status != StatusOK {
		t.Fatalf("v2 answered %+v %v", rp, ok)
	}
	c.settle()
	ms := r.members()
	p, m := ms[0].Disk, ms[1].Disk
	pn, mn := c.node(p), c.node(m)
	v2 := c.newest(pn, ch)
	r.recovery(false)
	c.rotAt(mn, ch, 0, sim.DamageRead)
	c.s.Partition(uint32(pn), uint32(mn), true)
	c.write(pg0, ch, 0, bytes.Repeat([]byte{0x33}, core.BlockSize))
	c.runFor(5_000)
	c.s.Crash(uint32(mn), func(int, int, core.LBA) bool { return false })
	c.s.Heal(uint32(pn), uint32(mn))
	c.s.Restart(uint32(mn))
	r.tick(10_000_000)
	if l := c.listed(pn, ch); l.Listed != v2 || !l.Image || l.Whole != v2 {
		t.Fatalf("primary %+v: the shape needs it listing %#x for its dropped write under the image flag", l, v2)
	}
	if l := c.listed(mn, ch); l.Listed != v2 || l.Whole == v2 {
		t.Fatalf("member %+v: the shape needs it listing %#x and lacking it", l, v2)
	}
	r.a.edits = []Edit{{PG: pg0, Disks: []uint32{m, p}}}
	r.tick(10_000_000)
	if ms := r.members(); ms[0].Disk != m || ms[1].Disk != p || ms[1].Mark != MarkUp || ms[0].Mark != MarkUp {
		t.Fatalf("members %v: the shape needs disk %d primary and disk %d an up member", ms, m, p)
	}
	r.recovery(true)
	r.tick(30_000_000)
	if rp, data := r.read(ch); rp.Status != StatusOK || len(data) == 0 || data[0] != 0x22 {
		t.Fatalf("acknowledged v2 reads %+v % x", rp, data[:min(len(data), 4)])
	}
}

// rep2, min_live 2: v1 is acknowledged on both members; v2 reaches the primary alone, gated as it waits for the member, when
// an edit puts the member first, both up, so the old primary keeps v2 gated. The member then restarts with v1's block
// rotted, holding v1 in doubt and nothing whole. Its peering keeps v1, which the old primary maps under its gated v2.
func TestAnEditMovingTheLeadOffAGatedWriteKeepsItsChunkFound(t *testing.T) {
	t.Parallel()
	geo, err := disklog.GeometryFor(diskBytes)
	if err != nil {
		t.Fatal(err)
	}
	r := seededSoleRunOn(t, 1, 2, 3, sim.DefaultSettings(), geo, nil)
	c := r.c
	ch := chunkIn(pg0, 1, 0)
	c.until(c.write(pg0, ch, 0, bytes.Repeat([]byte{0x11}, core.BlockSize)))
	c.settle()
	ms := r.members()
	p, m := ms[0].Disk, ms[1].Disk
	pn, mn := c.node(p), c.node(m)
	v1 := c.newest(pn, ch)
	r.recovery(false)
	c.s.Partition(uint32(pn), uint32(mn), true)
	c.write(pg0, ch, 0, bytes.Repeat([]byte{0x22}, core.BlockSize))
	c.runFor(5_000)
	r.a.edits = []Edit{{PG: pg0, Disks: []uint32{m, p}}}
	r.publish()
	c.runFor(5_000)
	c.rotAt(mn, ch, 0, sim.DamageRead)
	c.s.Crash(uint32(mn), func(int, int, core.LBA) bool { return false })
	c.s.Heal(uint32(pn), uint32(mn))
	c.s.Restart(uint32(mn))
	r.tick(10_000_000)
	if ms := r.members(); ms[0].Disk != m || ms[1].Disk != p || ms[1].Mark != MarkUp || ms[0].Mark != MarkUp {
		t.Fatalf("members %v: the shape needs disk %d primary and disk %d an up member", ms, m, p)
	}
	if l := c.listed(pn, ch); l.Version != v1 {
		t.Fatalf("old primary %+v: the shape needs it mapping v1 %#x", l, v1)
	}
	r.recovery(true)
	r.tick(30_000_000)
	if rp, data := r.read(ch); rp.Status != StatusOK || len(data) == 0 || data[0] != 0x11 {
		t.Fatalf("acknowledged v1 reads %+v % x", rp, data[:min(len(data), 4)])
	}
}
