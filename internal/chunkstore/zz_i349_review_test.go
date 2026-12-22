package chunkstore

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

type issueRun struct {
	*dcluster
	t           *testing.T
	small       int
	id          uint32
	last        core.RequestID
	pg          core.PGID
	old, missed core.ChunkID
}

func (d *issueRun) put(ch core.ChunkID, blocks int) {
	const step = 64
	for b := 0; b < blocks; b += step {
		w := d.write(d.pg, ch, uint32(b)*core.BlockSize, bytes.Repeat([]byte{1}, step*core.BlockSize))
		d.last = w
		if !d.answered(w, 5*sec) || d.reply(w).Status != StatusOK {
			d.t.Fatalf("write at block %d of %v answered %+v", b, ch, d.cl.replies[w])
		}
	}
}

// persist sends the write until it is answered for good or limit passes.
func (d *issueRun) persist(w core.RequestID, ch core.ChunkID, data []byte, limit core.Tick) (Status, bool) {
	end, sent := d.s.Time()+limit, d.s.Time()
	for retry := core.Tick(ClientRetryAfter); d.s.Time() < end; {
		d.run(retry)
		rp, ok := d.cl.replies[w]
		if ok && final(rp.Status) {
			return rp.Status, true
		}
		if ok || d.s.Time()-sent > 4*sec {
			retry, sent = min(2*retry, ClientRetryMax), d.s.Time()
			d.resend(w, d.pg, ch, 0, data)
		}
	}
	return d.cl.replies[w].Status, false
}

// newIssueRun has disk 3, small, back from an outage that missed a whole chunk its log cannot take,
// every primary knowing its room as production reports it.
func newIssueRun(t *testing.T, oldBlocks int, prod bool) *issueRun {
	return newIssueRunOn(t, oldBlocks, prod, false)
}

func newIssueRunOn(t *testing.T, oldBlocks int, prod, own bool) *issueRun {
	geo, err := disklog.GeometryFor(diskBytes)
	if err != nil {
		t.Fatal(err)
	}
	tiny := disklog.Geometry{SegmentBlocks: smallSegmentBlocks, SegmentCount: 49}
	id, geos := uint32(3), []disklog.Geometry{geo, geo, tiny}
	if own {
		id, geos = 1, []disklog.Geometry{tiny, geo, geo}
	}
	d := &issueRun{id: id, t: t, dcluster: newDClusterOnDisks(t, 1, sim.DefaultSettings(), false, func(cfg *Config) {
		x := disklog.DefaultConfig().ScaledTo(tiny.DiskBlocks() * core.BlockSize)
		cfg.Log.NoReserve, cfg.Log.Reserve = false, 0
		cfg.Log.MaxReplayBytes, cfg.Log.CompactionStepBytes = x.MaxReplayBytes, x.CompactionStepBytes
		cfg.Log.MaxRecordBytes, cfg.CleanFree = 16*core.BlockSize, smallCleanFree
	}, geos...)}
	d.faulty[id] = true
	d.run(3 * sec)
	d.small = d.node(id)
	d.pg = core.PGID{Pool: testPool}
	for ; (d.primary(d.pg) == d.small) != own; d.pg.Index++ {
	}
	if prod {
		room := d.reps[d.small].Store().Room()
		t.Logf("disk 3: %d blocks, room %d", tiny.DiskBlocks(), room)
		for n := range d.reps {
			d.call(n, func(ctx *core.Context, r *Replica, _ *ReplicaOutput) {
				r.SetDisk(id, tiny.DiskBlocks(), tiny.DiskBlocks()-room)
			})
		}
	}
	d.old, d.missed = chunkIn(d.pg, 4, 1), chunkIn(d.pg, 4, 0)
	d.put(d.old, oldBlocks)
	others := []uint32{uint32(d.node(id%3 + 1)), uint32(d.node((id+1)%3 + 1)), d.rcluster.auth.Node, d.rcluster.client.Node}
	for _, k := range others {
		d.s.Partition(uint32(d.small), k, false)
	}
	d.cut = map[int]bool{d.small: true}
	d.run(NodeDownAfter + 5*sec)
	d.put(d.missed, core.BlocksPerChunk)
	for _, k := range others {
		d.s.Heal(uint32(d.small), k)
	}
	delete(d.cut, d.small)
	d.call(d.small, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetTable(ctx, d.table, out) })
	for end := d.s.Time() + 60*sec; d.listed(d.small, d.missed).ListedIn == 0; d.run(10_000) {
		if d.s.Time() > end {
			t.Fatal("disk 3 never came back to the PG")
		}
	}
	return d
}

func (d *issueRun) state(when string) {
	st := d.reps[d.small].Store()
	ds, down := d.det.Down(d.id)
	d.t.Logf("%s: t=%d s down=%v %+v storeFull=%v free=%d outside=%d fill=%d marks=%d", when, d.s.Time()/sec, down, ds, st.Full(), st.Log().FreeSegments(), st.Log().FreeOutsideReserve(), st.Fill(), d.marks())
}

// After the mark the client deletes the disk's other chunk: the room the copy lacked is there to
// have, so the disk must come back.
func TestZZIssue349(t *testing.T) {
	for _, prod := range []bool{false, true} {
		d := newIssueRun(t, 832, prod)
		d.state("back")
		data := bytes.Repeat([]byte{3}, core.BlockSize)
		st, ok := d.persist(d.write(d.pg, d.missed, 0, data), d.missed, data, 40*sec)
		t.Logf("prod=%v write: %v %v", prod, st, ok)
		d.state("written")
		_, e := d.table.entry(d.pg)
		p := d.update(PGFields{Epoch: d.table.Epoch, PG: d.pg, Interval: e.Interval}, d.old, 0, nil, core.ChunkSize, nil)
		if !d.answered(p, 20*sec) || d.reply(p).Status != StatusOK {
			t.Fatalf("punch answered %+v", d.cl.replies[p])
		}
		for range 4 {
			d.run(300 * sec)
			d.state("after delete")
		}
		_, stuck := d.det.Down(3)
		if stuck {
			d.s.Crash(uint32(d.small), func(int, int, core.LBA) bool { return false })
			d.s.Restart(uint32(d.small))
			d.run(300 * sec)
			d.state("restarted")
		}
		if stuck {
			t.Errorf("prod=%v: disk 3 still down 20 min after its other chunk was deleted", prod)
		}
	}
}
