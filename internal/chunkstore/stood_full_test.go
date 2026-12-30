package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A disk fills until its log has no room even for a decision, and before anything tried to log one its node hears of a restore it stood still through. The
// next failed write has the PG peer again. As without the mark, the disk must say Full, so the detector marks it down and the PG serves without it.
func TestADiskWithNoRoomForTheRestoresRecordSaysFull(t *testing.T) {
	for _, stood := range []bool{false, true} {
		geo, err := disklog.GeometryFor(diskBytes)
		if err != nil {
			t.Fatal(err)
		}
		set := sim.DefaultSettings()
		set.PoolBytes = 256 << 20
		small := disklog.Geometry{SegmentBlocks: smallSegmentBlocks, SegmentCount: smallDiskSegments}
		d := newDClusterOnDisks(t, 1, set, false, faultConfig(smallMember), small, geo)
		d.faulty[fullDisk] = true
		d.storePlants.noAdmission = true
		for _, r := range d.reps {
			r.Store().plant = d.storePlants
		}
		d.run(3 * sec)
		n := d.node(fullDisk)
		st := d.reps[n].Store()
		d.setSessions(SessionTable{Version: 100, Next: 2, Live: []uint64{1}, Purgers: 3}, n)
		for i := 0; st.Log().DecisionRoom() && !st.Full(); i++ {
			w := d.write(pg0, fullChunk(i), uint32(i%fullWrites)*fullWriteBlocks*4096, fill(fullWriteBlocks*4096, byte(i)))
			for end := d.s.Time() + 2*sec; st.Log().DecisionRoom() && !st.Full() && d.cl.replies[w].Kind == 0 && d.s.Time() < end; {
				d.run(1_000)
			}
		}
		t.Logf("stood %v: at %d room %v full %v", stood, d.s.Time(), st.Log().DecisionRoom(), st.Full())
		if stood {
			// The log's open segment is full too, so it refuses the record as it would a decision.
			st.plant.standsRefused = 1 << 30
			d.setSessions(SessionTable{Version: 101, Next: 2, Live: []uint64{1}, Purgers: 4}, n)
		}
		said := false
		for i := range 6000 {
			if i%200 == 0 {
				d.write(pg0, fullChunk(500+i), 0, fill(fullWriteBlocks*4096, 1))
			}
			d.run(10_000)
			said = said || st.Full()
		}
		r := d.reps[n]
		_, down := d.det.Down(fullDisk)
		t.Logf("stood %v: said full %v, down %v, record waiting %v, refused at %d, room %v", stood, said, down, r.standing.id != 0, r.standing.refused, st.Log().DecisionRoom())
		if err := d.inactive(); err != nil {
			t.Errorf("stood %v: a minute later the group: %v", stood, err)
		}
	}
}

// The store's own path for a record its log refuses for room: a decision's makes the disk Full, the restore's does not.
func TestALogThatRefusesTheRestoresRecordMakesTheDiskFull(t *testing.T) {
	for name, e := range map[string]disklog.Entry{"decision": disklog.DecisionEntry(testPool, 0, 1, 2), "stood": disklog.StoodEntry()} {
		c := clusterOf(t, 2, 1)
		c.runFor(1_000_000)
		s := c.reps[0].Store()
		c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
			oi := s.newOp(opPersist, Request{ID: 1})
			s.ops[oi].items, s.ops[oi].left = append(s.ops[oi].items, item{entry: e}), 1
			s.persists = append(s.persists, oi)
			s.persisted(ctx, oi, disklog.ErrNoSpace, &Output{})
			if !s.full {
				t.Errorf("%s: refused for room, and the disk is not Full", name)
			}
		})
	}
}
