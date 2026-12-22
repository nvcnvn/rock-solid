package chunkstore

import (
	"bytes"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// noRoomSegments is the small member's disk in the refused-copy run: 49 segments of 256 KiB, as
// seed 2147483660144 of TestPeeringKeepsAcknowledgedWritesAcrossPrimaries drew it.
const noRoomSegments = 49

// A disk whose log has no room for a whole-chunk copy, though the primary counts room for it (here
// as it is given the log's reserve alone, without what headers and open segments take), refuses the
// recovery write (#333), as a member of PG 0 or as PG 2's primary copying onto itself, there with a
// client write waiting on the chunk too:
//   - disk 3, on the small disk, holds a chunk of the PG;
//   - it is marked down, a whole chunk and a block of another are written to the PG beside it, and
//     it is marked up;
//   - the primary copies the chunk onto disk 3, which refuses it, and the refusal ends the
//     interval; the authority starts the next one at each ask;
//   - 20 s later the first chunk is punched, which gives disk 3 the room.
//
// Until the punch the PG stays active, in a new interval at most once per fillHeld, though the copy
// is tried again; the tries take no segment of disk 3's log; and the write is refused, for its
// client to send again, neither held nor answered for good: NoSpace would drop it, though it may be
// a flush of data its writer was told is safe. After it the copy lands and the write is OK.
// A write waiting on the one block's copy, which fits, is OK while the whole chunk is refused.
func TestACopyRefusedForRoomIsHeldAndNoWriteWaitingOnItFails(t *testing.T) {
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
		d := disklog.DefaultConfig().ScaledTo(tiny.DiskBlocks() * core.BlockSize)
		cfg.Log.NoReserve, cfg.Log.Reserve = false, 0
		cfg.Log.MaxReplayBytes, cfg.Log.CompactionStepBytes = d.MaxReplayBytes, d.CompactionStepBytes
		cfg.Log.MaxRecordBytes, cfg.CleanFree = 16*core.BlockSize, smallCleanFree
	}, geo, geo, tiny)
	small := c.node(3)
	log := func() *disklog.Log { return c.reps[small].Store().Log() }
	for n := range c.reps {
		c.call(n, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
			r.SetDisk(3, tiny.DiskBlocks(), uint64(log().Reserve())*smallSegmentBlocks)
		})
	}
	old, missed, block := chunkIn(pg, 4, 1), chunkIn(pg, 4, 0), chunkIn(pg, 4, 2)
	fill := func(ch core.ChunkID, blocks int) {
		const step = 64
		for b := 0; b < blocks; b += step {
			w := c.write(pg, ch, uint32(b)*core.BlockSize, bytes.Repeat([]byte{1}, min(step, blocks)*core.BlockSize))
			c.settle()
			if rp := c.reply(w); rp.Status != StatusOK {
				t.Fatalf("write at block %d of chunk %v answered %+v", b, ch, rp)
			}
		}
	}
	fill(old, 768)
	c.publish(c.next(func(t *Table) { mark(t, pg, 3, MarkDown) }), true)
	fill(missed, core.BlocksPerChunk)
	fill(block, 1)
	c.publish(c.next(func(t *Table) { mark(t, pg, 3, MarkUp) }), true)
	var w core.RequestID
	data := bytes.Repeat([]byte{3}, core.BlockSize)
	if write {
		w = c.write(pg, missed, 0, data)
	}
	intervals := 0
	serve := func(run core.Tick) {
		for end := c.s.Time() + run; c.s.Time() < end; {
			asked, acts := len(c.asks), len(c.activations)
			c.runFor(100_000)
			if rp, ok := c.cl.replies[w]; ok && !final(rp.Status) {
				c.resend(w, pg, missed, 0, data)
			}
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
	}
	const run = 20 * sec
	free := log().FreeSegments()
	serve(sec)
	if write {
		fits := c.write(pg, block, 0, data)
		serve(sec)
		if rp := c.reply(fits); rp.Status != StatusOK {
			t.Fatalf("a write waiting on a copy of one block answered %+v while disk 3 refuses a whole chunk", rp)
		}
	}
	serve(run)
	if c.reps[small].Store().cl.refused != RefusedRoom || c.listed(small, missed).ListedIn == 0 {
		t.Fatalf("disk 3 had room for the copy: %d free segments outside its reserve", log().FreeOutsideReserve())
	}
	if rp, ok := c.cl.replies[w]; ok && final(rp.Status) {
		t.Fatalf("the write waiting on the copy was answered %+v for good with no room for the copy", rp)
	}
	if err := c.heldWrites(nil); err != nil {
		t.Fatal(err)
	}
	_, e := c.table.entry(pg)
	p, _ := e.primary()
	r := c.reps[c.node(p)]
	if l := r.leads[r.lead(pg)]; intervals < 2 || intervals > 2+int((run+2*sec)/fillHeld) || l.interval != e.Interval || !l.active {
		t.Fatalf("PG %d took %d intervals in 22 s and its primary leads interval %d (active %v) of %d", pg.Index, intervals, l.interval, l.active, e.Interval)
	}
	if now := log().FreeSegments(); now+1 < free {
		t.Fatalf("the refused copies took disk 3 from %d free segments to %d", free, now)
	}
	punch := c.update(PGFields{Epoch: c.table.Epoch, PG: pg, Interval: e.Interval}, old, 0, nil, core.ChunkSize, nil)
	serve(run)
	if rp := c.reply(punch); rp.Status != StatusOK {
		t.Fatalf("the punch of the first chunk answered %+v", rp)
	}
	if x := c.listed(small, missed); x.ListedIn != 0 {
		t.Fatalf("disk 3 still lacks the chunk 20 s after it got room, listed in %d", x.ListedIn)
	}
	if write {
		if rp := c.reply(w); rp.Status != StatusOK {
			t.Fatalf("the write waiting on the copy answered %+v once it landed", rp)
		}
		c.blockIs(small, missed, 0, 3)
	}
}

// Disks 4 and d of PG 0 lack a chunk, and d, a member or the primary itself, just refused another PG's
// copy for room. A client write to the chunk has it copied onto disk 4 at once and onto d once fillHeld
// has passed, in the same interval, and is then OK, and every member holds the newest bytes.
func TestAChunkCopiedPastADiskThatRefusedIsCopiedToItLater(t *testing.T) {
	t.Parallel()
	for _, d := range []uint32{1, 3} {
		t.Run(fmt.Sprintf("disk %d", d), func(t *testing.T) {
			t.Parallel()
			tbl := rtable(1, 2)
			tbl.Pools[0].PGs[0].Members = append(tbl.Pools[0].PGs[0].Members, Member{Disk: 4, Leaving: true})
			c := newRCluster(t, tbl)
			ch := chunkIn(pg0, 1, 0)
			marks := func(m Mark) Table {
				return c.next(func(t *Table) {
					_, e := t.entry(pg0)
					setInterval(t, pg0, e.Interval+1)
					e.Members[d-1].Mark, e.Members[3].Mark = m, m
				})
			}
			c.publish(marks(MarkDown), true)
			c.writeWhole(pg0, ch, 0, 1, 1)
			c.writeWhole(pg0, ch, 1, 1, 2)
			up := marks(MarkUp)
			refused := func() {
				c.call(0, func(ctx *core.Context, r *Replica, _ *ReplicaOutput) {
					r.disk(d).noSpace, r.disk(d).noSpaceOf = max(ctx.Now, 1), 1
				})
			}
			refused()
			c.publish(up, true)
			refused()
			data := bytes.Repeat([]byte{3}, core.BlockSize)
			w := c.write(pg0, ch, 0, data)
			c.runFor(sec)
			if on, on4 := c.listed(int(d-1), ch).ListedIn, c.listed(3, ch).ListedIn; on == 0 || on4 != 0 {
				t.Fatalf("the chunk is listed on disk %d in interval %d and on disk 4 in %d, want on disk %d alone", d, on, on4, d)
			}
			for end := c.s.Time() + 3*fillHeld; c.s.Time() < end; c.runFor(100_000) {
				if rp, ok := c.cl.replies[w]; ok && final(rp.Status) {
					break
				} else if ok {
					c.resend(w, pg0, ch, 0, data)
				}
			}
			if rp := c.reply(w); rp.Status != StatusOK {
				t.Fatalf("the write waiting on the copies answered %+v", rp)
			}
			if k := c.pgFields(pg0).Interval; k != 3 {
				t.Fatalf("the PG is in interval %d, want 3", k)
			}
			c.settle()
			for n := range c.reps {
				c.blockIs(n, ch, 0, 3)
				c.blockIs(n, ch, 1, 2)
			}
		})
	}
}

// A member whose disk never gets room holds a client write to a chunk it lacks for a bounded time:
// its store, still refusing the copy copyShortAfter after it first did, says it is full, the
// detector marks it down, and the write is OK on the other members, never NoSpace. The disk stays
// down, as only its free segments holding the copy bring it back, so it is marked once.
func TestAWriteWaitingOnAMemberWithNoRoomIsAnsweredWithoutIt(t *testing.T) {
	t.Parallel()
	for _, record := range []uint64{3, 16} {
		geo, err := disklog.GeometryFor(diskBytes)
		if err != nil {
			t.Fatal(err)
		}
		tiny := disklog.Geometry{SegmentBlocks: smallSegmentBlocks, SegmentCount: noRoomSegments}
		d := newDClusterOnDisks(t, 1, sim.DefaultSettings(), false, func(cfg *Config) {
			x := disklog.DefaultConfig().ScaledTo(tiny.DiskBlocks() * core.BlockSize)
			cfg.Log.NoReserve, cfg.Log.Reserve = false, 0
			cfg.Log.MaxReplayBytes, cfg.Log.CompactionStepBytes = x.MaxReplayBytes, x.CompactionStepBytes
			cfg.Log.MaxRecordBytes, cfg.CleanFree = record*core.BlockSize, smallCleanFree
		}, geo, geo, tiny)
		d.faulty[3] = true
		d.run(3 * sec)
		small := d.node(3)
		pg := core.PGID{Pool: testPool}
		for ; d.primary(pg) == small; pg.Index++ {
		}
		old, missed := chunkIn(pg, 4, 1), chunkIn(pg, 4, 0)
		put := func(ch core.ChunkID, blocks int) {
			const step = 64
			for b := 0; b < blocks; b += step {
				w := d.write(pg, ch, uint32(b)*core.BlockSize, bytes.Repeat([]byte{1}, step*core.BlockSize))
				if !d.answered(w, 5*sec) || d.reply(w).Status != StatusOK {
					t.Fatalf("write at block %d of %v answered %+v", b, ch, d.cl.replies[w])
				}
			}
		}
		put(old, 832)
		others := []uint32{uint32(d.node(1)), uint32(d.node(2)), d.rcluster.auth.Node, d.rcluster.client.Node}
		for _, k := range others {
			d.s.Partition(uint32(small), k, false)
		}
		d.cut = map[int]bool{small: true}
		d.run(NodeDownAfter + 5*sec)
		put(missed, core.BlocksPerChunk)
		for _, k := range others {
			d.s.Heal(uint32(small), k)
		}
		delete(d.cut, small)
		d.call(small, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetTable(ctx, d.table, out) })
		for end := d.s.Time() + 60*sec; d.listed(small, missed).ListedIn == 0; d.run(10_000) {
			if d.s.Time() > end {
				t.Fatal("disk 3 never came back to the PG")
			}
		}
		const bound = copyShortAfter + 3*fillHeld
		data, marks, from := bytes.Repeat([]byte{3}, core.BlockSize), d.marks(), d.s.Time()
		w := d.write(pg, missed, 0, data)
		for retry := core.Tick(ClientRetryAfter); d.s.Time() < from+bound; {
			d.run(retry)
			rp, ok := d.cl.replies[w]
			if ok && final(rp.Status) {
				break
			}
			if ok {
				retry = min(2*retry, ClientRetryMax)
				d.resend(w, pg, missed, 0, data)
			}
		}
		if rp, ok := d.cl.replies[w]; !ok || rp.Status != StatusOK {
			t.Fatalf("records of %d blocks: %d s after it was sent the write is answered %v, %+v", record, bound/sec, ok, rp)
		}
		if st, down := d.det.Down(3); !down || !st.Full {
			t.Fatalf("records of %d blocks: the write is OK with disk 3 down %v, %+v", record, down, st)
		}
		d.run(2 * FlapWindow)
		if n := d.marks() - marks; n != 1 {
			t.Fatalf("records of %d blocks: disk 3's mark changed %d times in 20 min with no room", record, n)
		}
	}
}

// A disk full for refusing recovery copies logs a write of the interval it is up in after the table that marks it down is
// made and before its node takes it, as the spec's disk does before its Fill.
func TestConformScriptedCopyFull(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(1, 2))
	c.conformBegin()
	ch, block := chunkIn(pg0, 1, 0), make([]byte, core.BlockSize)
	put := func() {
		block[0]++
		id := c.write(pg0, ch, 0, block)
		c.settle()
		if rp := c.reply(id); rp.Status != StatusOK {
			t.Fatalf("write %d answered %+v", block[0], rp)
		}
	}
	put()
	m := c.node(3)
	c.call(m, func(ctx *core.Context, r *Replica, _ *ReplicaOutput) {
		r.st.copies = copyShort{since: 1, last: ctx.Now, blocks: int(r.st.log.WriteRoom()), full: true}
	})
	put()
	down := c.next(func(t *Table) { mark(t, pg0, 3, MarkDown) })
	c.noteTable(&down)
	before := c.newest(m, ch)
	put()
	if !c.reps[m].stFull || c.newest(m, ch) == before {
		t.Fatalf("disk 3 full %v, its newest version still %d", c.reps[m].stFull, before)
	}
	c.table = down
	for n := range c.reps {
		c.call(n, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetTable(ctx, down, out) })
	}
	c.untilActive()
	put()
	conformWrite(t, "scripted-copy-full", c)
}
