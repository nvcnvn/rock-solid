package chunkstore

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// fullDisk is the disk whose log fills: node 0's, on the fault run's small disk, the other
// nodes' on the default; the run writes fullWriteBlocks at a time, fullWrites to a chunk.
const (
	fullDisk        = 1
	fullWriteBlocks = 16
	fullWrites      = core.BlocksPerChunk / fullWriteBlocks
)

func fullChunk(i int) core.ChunkID { return chunkIn(pg0, 4, uint32(i/fullWrites)) }

// fullMember fills fullDisk's log with writes of new blocks to PG 0 on the stand-in authority, with
// the detector and plant set, until its store is Full: from then each of its PGs must leave it out to
// peer. It returns the cluster at that point and the next write's index.
func fullMember(t *testing.T, seed uint64, plant func(*dcluster)) (*dcluster, int) {
	geo, err := disklog.GeometryFor(diskBytes)
	if err != nil {
		t.Fatal(err)
	}
	set := sim.DefaultSettings()
	set.PoolBytes = 256 << 20
	small := disklog.Geometry{SegmentBlocks: smallSegmentBlocks, SegmentCount: smallDiskSegments}
	d := newDClusterOnDisks(t, seed, set, false, faultConfig(smallMember), small, geo)
	d.faulty[fullDisk] = true
	d.storePlants.noAdmission = true
	for _, r := range d.reps {
		r.Store().plant = d.storePlants
	}
	if plant != nil {
		plant(d)
		for _, r := range d.reps {
			r.plant = d.replicaPlants
		}
	}
	d.run(3 * sec)
	st := d.reps[d.node(fullDisk)].Store()
	i := 0
	for ; !st.Full(); i++ {
		if i == smallDiskSegments*smallSegmentBlocks/fullWriteBlocks {
			t.Fatalf("seed %d: disk %d never full after %d writes", seed, fullDisk, i)
		}
		w := d.write(pg0, fullChunk(i), uint32(i%fullWrites)*fullWriteBlocks*core.BlockSize, fill(fullWriteBlocks*core.BlockSize, byte(i)))
		d.answered(w, 2*sec)
	}
	return d, i
}

// answered runs the cluster until request id is answered or for limit, whichever is first.
func (d *dcluster) answered(id core.RequestID, limit core.Tick) bool {
	for end := d.s.Time() + limit; d.s.Time() < end; d.run(10_000) {
		if _, ok := d.cl.replies[id]; ok {
			return true
		}
	}
	return false
}

// activatedWithout reports whether PG 0's current interval activated with fullDisk marked down in it.
func (d *dcluster) activatedWithout() error {
	_, e := d.table.entry(pg0)
	for _, m := range e.Members {
		if m.Disk == fullDisk && m.Mark != MarkDown {
			return fmt.Errorf("disk %d is %v in PG 0's interval %d", fullDisk, m.Mark, e.Interval)
		}
	}
	if err := d.inactive(); err != nil {
		return err
	}
	return d.heldWrites()
}

// A member whose log fills for good is marked down as full within a heartbeat, and PG 0 peers and
// activates without it, settling the gated writes its other members hold, and takes an overwrite
// again (a new block finds the pool past write_limit with the full disk counted in it).
func TestAPGPeersWithoutAFullMember(t *testing.T) {
	t.Parallel()
	d, _ := fullMember(t, 1, nil)
	d.run(RetryAfter + sec)
	if st, ok := d.det.Down(fullDisk); !ok || !st.Full {
		t.Fatalf("disk %d full a heartbeat ago: down %v, %+v", fullDisk, ok, st)
	}
	d.run(5 * sec)
	if err := d.activatedWithout(); err != nil {
		t.Fatal(err)
	}
	for n, r := range d.reps {
		if n != d.node(fullDisk) && r.Store().Gated(testPool, 4)[0] != 0 {
			t.Fatalf("disk %d keeps %d of PG 0's writes gated", d.ids[n], r.Store().Gated(testPool, 4)[0])
		}
	}
	w := d.write(pg0, fullChunk(0), 0, fill(core.BlockSize, 1))
	if !d.answered(w, 2*sec) || d.reply(w).Status != StatusOK {
		t.Fatalf("a write after disk %d was marked down: %+v", fullDisk, d.cl.replies[w])
	}
}

// noFullFail breaks the run as neg-no-full-fail breaks PeeringSettles: the detector ignores full,
// and PG 0 neither activates nor takes a write while its full disk stays up.
func TestPlantedFullDiskBugsBreakTheRun(t *testing.T) {
	t.Parallel()
	d, i := fullMember(t, 1, func(d *dcluster) { d.det.noFullFail = true })
	d.run(RetryAfter + 6*sec)
	w := d.write(pg0, fullChunk(i), 0, fill(core.BlockSize, 1))
	if d.answered(w, 5*sec) && d.reply(w).Status == StatusOK || d.inactive() == nil {
		t.Fatalf("noFullFail: PG 0 took a write (%+v) or activated with its full disk up", d.cl.replies[w])
	}
}
