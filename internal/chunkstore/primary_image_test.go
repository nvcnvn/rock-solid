package chunkstore

import (
	"bytes"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// imageAfterLoss is rep2 with no restart and no move: Y reaches the primary alone as the interval ends, so the next peering
// drops it and leaves the primary, X's image, off the list with an image entry. The other member's disk dies before the primary recovers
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
	if l := c.listed(c.node(p), ch); l.Version == 0 || l.Version != l.Whole || l.Listed > l.Version {
		t.Fatalf("primary %+v: the shape needs it holding X, Y dropped", l)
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

// With forgetImage the decision lists the primary though its copy is X's image, and X, whole on the primary, is unfound.
func TestForgetImageLeavesTheChunkUnfound(t *testing.T) {
	t.Parallel()
	if rp, _ := imageAfterLoss(t, func(p *replicaPlants) { p.forgetImage = true }); rp.Status != StatusUnfound {
		t.Fatalf("X read %+v", rp)
	}
}

// rep2 with min_live 1: X lands on the other member while the primary is down, so when it returns it lists nothing of the
// chunk yet lacks X. Its copy is no image of X, so its decision lists it.
func TestAPrimaryLackingTheKeptVersionIsListed(t *testing.T) {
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
	if l := c.listed(n, ch); l.Listed != rp.Version || l.ListedIn == 0 {
		t.Fatalf("primary %+v lacks %#x of %v but is not listed for it", l, rp.Version, ch)
	}
}

// rep2, min_live 2: v1 and then v2 are acknowledged on both members; v3 reaches the primary alone and the member crashes with
// v2's block rotted, so it reports v2 in doubt over v1. The next peering keeps v2: the primary drops its own gated v3 and,
// v2's image, persists an image entry, the member lists the chunk for v2. Before recovery an edit puts the member first,
// both up. The old primary, listing nothing and holding v2 whole, is v2's source.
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
	if l := c.listed(pn, ch); l.ListedIn != 0 || l.Whole != v2 {
		t.Fatalf("primary %+v: the shape needs it holding %#x and listing nothing", l, v2)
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
// rotted, holding v1 in doubt and nothing whole. Its peering keeps v1, of which the old primary's copy is the image under
// its gated v2. Before recovery the new primary counts no chunk unfound, the old primary its source.
func TestAnEditMovingTheLeadOffAGatedWriteKeepsItsChunkFound(t *testing.T) {
	t.Parallel()
	unfound, rp, data, _ := leadOffGatedWrite(t, nil)
	if unfound != 0 {
		t.Fatalf("the new primary counts %d chunks unfound while the old primary's copy is v1's image", unfound)
	}
	if rp.Status != StatusOK || len(data) == 0 || data[0] != 0x11 {
		t.Fatalf("acknowledged v1 reads %+v % x", rp, data[:min(len(data), 4)])
	}
}

// With listImageHolder the decision lists the old primary though its copy is v1's image, and v1 is unfound.
func TestListImageHolderLeavesTheChunkUnfound(t *testing.T) {
	t.Parallel()
	if _, rp, _, _ := leadOffGatedWrite(t, func(p *replicaPlants) { p.listImageHolder = true }); rp.Status != StatusUnfound {
		t.Fatalf("v1 read %+v", rp)
	}
}

// The old primary's v2 is gated and never mapped, so its copy is v1's image and the decision lists nothing of it. Under
// CONFORM_PLANTS naming listImageHolder the trace of the run that lists it is kept too, for the spec to reject.
func TestConformScriptedGatedImage(t *testing.T) {
	t.Parallel()
	_, _, _, c := leadOffGatedWrite(t, nil)
	conformWrite(t, "scripted-gated-image", c)
	if slices.Contains(strings.Fields(os.Getenv("CONFORM_PLANTS")), "listImageHolder") {
		_, _, _, c = leadOffGatedWrite(t, func(p *replicaPlants) { p.listImageHolder = true })
		conformWrite(t, "scripted-gated-image-listed", c)
	}
}

// leadOffGatedWrite returns the chunks the new primary counts unfound before recovery, the read of the chunk after it, and
// the cluster, its trace begun before v1.
func leadOffGatedWrite(t *testing.T, plant func(*replicaPlants)) (uint32, Response, []byte, *rcluster) {
	geo, err := disklog.GeometryFor(diskBytes)
	if err != nil {
		t.Fatal(err)
	}
	r := seededSoleRunOn(t, 1, 2, 3, sim.DefaultSettings(), geo, nil)
	c := r.c
	c.conformBegin()
	ch := chunkIn(pg0, 1, 0)
	c.until(c.write(pg0, ch, 0, bytes.Repeat([]byte{0x11}, core.BlockSize)))
	c.settle()
	if plant != nil {
		plantAll(c, plant)
	}
	ms := r.members()
	p, m := ms[0].Disk, ms[1].Disk
	pn, mn := c.node(p), c.node(m)
	v1 := c.newest(pn, ch)
	plantAll(c, func(p *replicaPlants) { p.noRecovery = true })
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
	unfound, _ := c.reps[mn].Unfound(pg0)
	r.recovery(true)
	r.tick(30_000_000)
	rp, data := r.read(ch)
	return unfound, rp, data, c
}

// rep2, min_live 2: v1 is acknowledged on both members; v2 reaches the primary alone, gated, when an edit puts the member
// first, both up. The new primary's peering keeps v1 with the old primary its image member, but the old primary restarts
// past a lost record that takes v1 before the decision's persist reaches it, so it refuses the list, and the next interval
// lists the chunk. The new primary's disk is then lost, and v1 reads unfound. With listPastRestart the old primary persists
// the image entry though it holds none of v1, and the read after the loss answers without v1.
func TestAListPastARestartDropsAnAckedWrite(t *testing.T) {
	t.Parallel()
	for _, plant := range []bool{false, true} {
		rp, data := listPastRestartRun(t, plant)
		if dropped := rp.Status == StatusOK && (len(data) == 0 || data[0] != 0x11); dropped != plant {
			t.Fatalf("listPastRestart %v: acknowledged v1 reads %+v % x", plant, rp, data[:min(len(data), 4)])
		}
	}
}

func listPastRestartRun(t *testing.T, plant bool) (Response, []byte) {
	geo, err := disklog.GeometryFor(diskBytes)
	if err != nil {
		t.Fatal(err)
	}
	r := seededSoleRunOn(t, 1, 2, 3, sim.DefaultSettings(), geo, nil)
	c := r.c
	ch := chunkIn(pg0, 1, 0)
	c.until(c.write(pg0, ch, 0, bytes.Repeat([]byte{0x11}, core.BlockSize)))
	c.settle()
	plantAll(c, func(p *replicaPlants) { p.listPastRestart = plant })
	ms := r.members()
	p, m := ms[0].Disk, ms[1].Disk
	pn, mn := c.node(p), c.node(m)
	e, ok := c.reps[pn].Store().Index().Lookup(testPool, ch, 0)
	if !ok || e.Header == 0 {
		t.Fatal("the primary maps no block 0 of v1")
	}
	r.recovery(false)
	c.s.Partition(uint32(pn), uint32(mn), true)
	c.write(pg0, ch, 0, bytes.Repeat([]byte{0x22}, core.BlockSize))
	c.runFor(5_000)
	c.drop = func(d int, a *core.Action) bool {
		return d == mn && a.Kind == core.ActNetSend && a.Peer.Node == uint32(pn) && a.Msg.Len >= headSize && Kind(a.Msg.Body[1]) == KindPersist
	}
	r.a.edits = []Edit{{PG: pg0, Disks: []uint32{m, p}}}
	r.publish()
	c.s.Heal(uint32(pn), uint32(mn))
	imaged := func() bool {
		i := c.reps[mn].lead(pg0)
		return i >= 0 && c.reps[mn].leads[i].peer != nil && c.reps[mn].leads[i].peer.decided &&
			slices.ContainsFunc(c.reps[mn].leads[i].peer.replies, func(rp peerReply) bool { return rp.disk == p && len(rp.imaged) == 1 })
	}
	for range 40 {
		if imaged() {
			break
		}
		r.tick(500_000)
	}
	if !imaged() {
		t.Fatalf("members %v: the shape needs disk %d deciding with disk %d its image member", r.members(), m, p)
	}
	disklogtest.RotHeader(c.s.Node(uint32(pn)).Disk(0), e.Header, 60, 1)
	c.s.Crash(uint32(pn), func(int, int, core.LBA) bool { return false })
	c.s.Restart(uint32(pn))
	c.drop = nil
	c.runFor(2 * RetryAfter)
	if got := c.reps[mn].leads[c.reps[mn].lead(pg0)].active; got != plant {
		t.Fatalf("listPastRestart %v: the interval activated %v", plant, got)
	}
	r.lose(m)
	r.tick(DegradedRefillAfter + 2_000_000)
	r.declare(t, m)
	r.tick(5_000_000)
	r.recovery(true)
	r.tick(30_000_000)
	return r.read(ch)
}
