package chunkstore

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A disk whose log has no room for even one more record comes back from an outage having missed a delete.
func zzFullDelete(t *testing.T, own, known bool, record uint64, slack int) {
	geo, err := disklog.GeometryFor(diskBytes)
	if err != nil {
		t.Fatal(err)
	}
	tiny := disklog.Geometry{SegmentBlocks: smallSegmentBlocks, SegmentCount: noRoomSegments}
	id, geos := uint32(3), []disklog.Geometry{geo, geo, tiny}
	if own {
		id, geos = 1, []disklog.Geometry{tiny, geo, geo}
	}
	d := &shortRun{t: t, id: id, pg: core.PGID{Pool: testPool}, dcluster: newDClusterOnDisks(t, 1, sim.DefaultSettings(), false, func(cfg *Config) {
		x := disklog.DefaultConfig().ScaledTo(tiny.DiskBlocks() * core.BlockSize)
		cfg.Log.NoReserve, cfg.Log.Reserve = false, 0
		cfg.Log.MaxReplayBytes, cfg.Log.CompactionStepBytes = x.MaxReplayBytes, x.CompactionStepBytes
		cfg.Log.MaxRecordBytes, cfg.CleanFree = record*core.BlockSize, smallCleanFree
	}, geos...)}
	d.faulty[id] = true
	d.run(3 * sec)
	d.small = d.node(id)
	for ; (d.primary(d.pg) == d.small) != own; d.pg.Index++ {
	}
	st := func() *Store { return d.reps[d.small].Store() }
	if known {
		room := st().Room()
		for n := range d.reps {
			d.call(n, func(_ *core.Context, r *Replica, _ *ReplicaOutput) {
				r.SetDisk(id, tiny.DiskBlocks(), tiny.DiskBlocks()-room)
			})
		}
	}
	show := func(when string) {
		ds, down := d.det.Down(d.id)
		_, e := d.table.entry(d.pg)
		s := st()
		if s.log == nil {
			t.Logf("%s: no log", when)
			return
		}
		t.Logf("%s t=%ds: interval %d down %v %+v full %v outside %d writeroom %d fill %d listed old %d marks %d", when, d.s.Time()/sec, e.Interval, down, ds, s.Full(), s.log.FreeOutsideReserve(), s.log.WriteRoom(), s.Fill(), d.listed(d.small, d.old).ListedIn, d.marks())
	}
	d.old = chunkIn(d.pg, 4, 0)
	d.put(d.old, 256)
	n, stop := uint32(1), false
	for ; !stop; n++ {
		ch := chunkIn(d.pg, 4, n)
		for b := 0; b < core.BlocksPerChunk && !stop; b += 8 {
			w := d.write(d.pg, ch, uint32(b)*core.BlockSize, bytes.Repeat([]byte{1}, 8*core.BlockSize))
			if !d.answered(w, 5*sec) || d.reply(w).Status != StatusOK {
				t.Logf("fill write answered %+v", d.cl.replies[w])
				stop = true
			}
			stop = stop || st().log.FreeOutsideReserve() <= 0 && int(st().log.WriteRoom()) <= slack
		}
	}
	show("filled")
	others := []uint32{uint32(d.node(id%3 + 1)), uint32(d.node((id+1)%3 + 1)), d.rcluster.auth.Node, d.rcluster.client.Node}
	for _, k := range others {
		d.s.Partition(uint32(d.small), k, false)
	}
	d.cut = map[int]bool{d.small: true}
	d.run(NodeDownAfter + 5*sec)
	d.delete(d.old)
	for _, k := range others {
		d.s.Heal(uint32(d.small), k)
	}
	delete(d.cut, d.small)
	d.call(d.small, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetTable(ctx, d.table, out) })
	_, e := d.table.entry(d.pg)
	from := e.Interval
	for i := range 40 {
		d.run(30 * sec)
		if i < 8 || i%8 == 0 {
			show(fmt.Sprint("healed ", i))
		}
	}
	show("end")
	_, e = d.table.entry(d.pg)
	if n := e.Interval - from; n > 20 {
		t.Errorf("CHURN: %d intervals in 20 minutes", n)
	}
	if _, down := d.det.Down(d.id); down || d.listed(d.small, d.old).ListedIn != 0 {
		t.Errorf("STUCK: down %v", down)
	}
}

func TestZZFullDelete(t *testing.T) {
	for _, own := range []bool{false, true} {
		for _, known := range []bool{false, true} {
			for _, slack := range []int{0, 1, 8} {
				t.Run(fmt.Sprintf("own %v known %v slack %d", own, known, slack), func(t *testing.T) { t.Parallel(); zzFullDelete(t, own, known, 16, slack) })
			}
		}
	}
}
