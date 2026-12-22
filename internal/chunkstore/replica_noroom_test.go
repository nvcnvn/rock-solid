package chunkstore

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// noRoomSegments is the small member's disk in the refused-copy run: 49 segments of 256 KiB, as
// seed 2147483660144 of TestPeeringKeepsAcknowledgedWritesAcrossPrimaries drew it.
const noRoomSegments = 49

// A disk whose log has no room for a whole-chunk copy, though the primary counts room for it (its
// live blocks, reserve and a chunk under its size leave out the log's own segments), refuses each
// recovery write for room (#333), as a member of PG 0 or as PG 2's primary copying onto itself,
// there with a client write waiting on the chunk too:
//   - disk 3, on the small disk, holds a chunk of the PG;
//   - it is marked down, a whole chunk is written to the PG beside it, and it is marked up;
//   - the primary copies the chunk onto disk 3, whose log has no room, and the refusal ends the
//     interval; the authority starts the next one at each ask.
//
// A write waiting on the chunk is answered, NoSpace while disk 3 has no room, rather than held.
//
// The PG must settle, its primary leading its interval active, taking a new interval at most once
// per fillHeld. Copying again at each new interval, it took one per refusal and after the second
// stayed peering for good.
func TestARecoveryWriteRefusedForRoomDoesNotChurnIntervals(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		pg    core.PGID
		write bool
	}{{"member", pg0, false}, {"primary", pg2, false}, {"primary with a write", pg2, true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			refusedCopyRun(t, tc.pg, tc.write)
		})
	}
}

func refusedCopyRun(t *testing.T, pg core.PGID, write bool) {
	geo, err := disklog.GeometryFor(diskBytes)
	if err != nil {
		t.Fatal(err)
	}
	tiny := disklog.Geometry{SegmentBlocks: smallSegmentBlocks, SegmentCount: noRoomSegments}
	c := newRClusterOnDisks(t, rtable(4, 2), sim.New(1, sim.DefaultSettings()), func(cfg *Config) {
		d := disklog.DefaultConfig().ScaledTo(uint64(noRoomSegments) * smallSegmentBlocks * core.BlockSize)
		cfg.Log.NoReserve, cfg.Log.Reserve = false, 0
		cfg.Log.MaxReplayBytes, cfg.Log.CompactionStepBytes = d.MaxReplayBytes, d.CompactionStepBytes
		cfg.Log.MaxRecordBytes, cfg.CleanFree = 3*core.BlockSize, smallCleanFree
	}, geo, geo, tiny)
	for n := range c.reps {
		c.call(n, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
			for d := range uint32(3) {
				r.SetDisk(d+1, 1000*core.BlocksPerChunk, 0)
			}
		})
	}
	writeChunk := func(ch core.ChunkID, fill byte) {
		const blocks = 64
		for b := 0; b < core.BlocksPerChunk; b += blocks {
			w := c.write(pg, ch, uint32(b)*core.BlockSize, bytes.Repeat([]byte{fill}, blocks*core.BlockSize))
			c.settle()
			if rp := c.reply(w); rp.Status != StatusOK {
				t.Fatalf("write at block %d of chunk %v answered %+v", b, ch, rp)
			}
		}
	}
	writeChunk(chunkIn(pg, 4, 1), 1)
	c.publish(c.next(func(t *Table) { mark(t, pg, 3, MarkDown) }), true)
	writeChunk(chunkIn(pg, 4, 0), 2)
	c.publish(c.next(func(t *Table) { mark(t, pg, 3, MarkUp) }), true)
	var w core.RequestID
	if write {
		w = c.write(pg, chunkIn(pg, 4, 0), 0, bytes.Repeat([]byte{3}, core.BlockSize))
	}
	const run = 20 * sec
	intervals := 0
	for end := c.s.Time() + run; c.s.Time() < end; {
		asked, acts := len(c.asks), len(c.activations)
		c.runFor(10_000)
		ask := slices.ContainsFunc(c.asks[asked:], func(f PGFields) bool { return f.PG == pg })
		if !ask && len(c.activations) == acts {
			continue
		}
		c.publish(c.next(func(t *Table) {
			if _, e := t.entry(pg); ask {
				intervals++
				setInterval(t, pg, e.Interval+1)
			}
		}), false)
	}
	if st := c.reps[c.node(3)].Store(); st.cl.refused != RefusedRoom {
		t.Fatalf("disk 3 never refused a write for room: %d free segments outside its reserve", st.Log().FreeOutsideReserve())
	}
	if rp, ok := c.cl.replies[w]; write && (!ok || rp.Status != StatusOK && rp.Status != StatusNoSpace) {
		t.Fatalf("the write waiting on the copy: answered %v, %+v", ok, rp)
	}
	_, e := c.table.entry(pg)
	p, _ := e.primary()
	r := c.reps[c.node(p)]
	if l := r.leads[r.lead(pg)]; intervals > 2+int(run/fillHeld) || l.interval != e.Interval || !l.active {
		t.Fatalf("PG %d took %d intervals in 20 s and its primary leads interval %d (active %v) of %d", pg.Index, intervals, l.interval, l.active, e.Interval)
	}
}
