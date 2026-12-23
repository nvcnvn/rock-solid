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

// A disk that refused even the copy of a deleted chunk, which has no block, gets it once fillHeld has passed, in
// the same interval, and the primary serves on meanwhile.
func TestADeletedChunkRefusedForRoomIsCopiedLater(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(1, 2))
	ch, other := chunkIn(pg0, 1, 0), chunkIn(pg0, 1, 1)
	c.writeWhole(pg0, ch, 0, 4, 1)
	marks := func(m Mark) Table {
		return c.next(func(t *Table) {
			_, e := t.entry(pg0)
			setInterval(t, pg0, e.Interval+1)
			e.Members[2].Mark = m
		})
	}
	c.publish(marks(MarkDown), true)
	p := c.update(c.pgFields(pg0), ch, 0, nil, core.ChunkSize, nil)
	c.settle()
	if rp := c.reply(p); rp.Status != StatusOK {
		t.Fatalf("the delete answered %+v", rp)
	}
	refused := func() {
		c.call(0, func(ctx *core.Context, r *Replica, _ *ReplicaOutput) {
			r.disk(3).noSpace, r.disk(3).noSpaceOf = max(ctx.Now, 1), 0
		})
	}
	up := marks(MarkUp)
	refused()
	c.publish(up, true)
	refused()
	w := c.write(pg0, other, 0, bytes.Repeat([]byte{2}, core.BlockSize))
	c.runFor(sec)
	if rp := c.reply(w); rp.Status != StatusOK || c.listed(2, ch).ListedIn == 0 {
		t.Fatalf("a second after the refusal the write to another chunk is answered %+v and the deleted one is listed in %d", rp, c.listed(2, ch).ListedIn)
	}
	c.runFor(3 * fillHeld)
	if on, k := c.listed(2, ch).ListedIn, c.pgFields(pg0).Interval; on != 0 || k != 3 {
		t.Fatalf("the deleted chunk is listed in %d, in interval %d of the PG, want none in 3", on, k)
	}
}

// shortRun is a cluster with the real detector whose disk id, on node small, is back from an outage
// that missed a whole chunk its small log cannot take: it holds old, and lacks missed.
type shortRun struct {
	*dcluster
	t           *testing.T
	id          uint32
	small       int
	pg          core.PGID
	old, missed core.ChunkID
}

// newShortRun has the disk, of the given segments, take records of that many blocks and, with own set, lead the PG. With known
// set every primary knows its room, as production's heartbeats have them, and the client
// deletes old during the outage in that many punches, or not at all with 0.
func newShortRun(t *testing.T, segments uint32, record uint64, known, own bool, deletes int) *shortRun {
	geo, err := disklog.GeometryFor(diskBytes)
	if err != nil {
		t.Fatal(err)
	}
	tiny := disklog.Geometry{SegmentBlocks: smallSegmentBlocks, SegmentCount: segments}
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
	if known {
		room := d.reps[d.small].Store().Room()
		for n := range d.reps {
			d.call(n, func(_ *core.Context, r *Replica, _ *ReplicaOutput) {
				r.SetDisk(id, tiny.DiskBlocks(), tiny.DiskBlocks()-room)
			})
		}
	}
	d.old, d.missed = chunkIn(d.pg, 4, 1), chunkIn(d.pg, 4, 0)
	d.put(d.old, 832+int(segments-noRoomSegments)*smallSegmentBlocks)
	others := []uint32{uint32(d.node(id%3 + 1)), uint32(d.node((id+1)%3 + 1)), d.rcluster.auth.Node, d.rcluster.client.Node}
	for _, k := range others {
		d.s.Partition(uint32(d.small), k, false)
	}
	d.cut = map[int]bool{d.small: true}
	d.run(NodeDownAfter + 5*sec)
	d.put(d.missed, core.BlocksPerChunk)
	for i := range uint32(deletes) {
		d.punch(d.old, i*core.ChunkSize/uint32(deletes), core.ChunkSize/uint32(deletes))
	}
	for _, k := range others {
		d.s.Heal(uint32(d.small), k)
	}
	delete(d.cut, d.small)
	d.call(d.small, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetTable(ctx, d.table, out) })
	for end := d.s.Time() + 60*sec; d.listed(d.small, d.missed).ListedIn == 0; d.run(10_000) {
		if d.s.Time() > end {
			t.Fatalf("disk %d never came back to the PG", id)
		}
	}
	return d
}

func (d *shortRun) put(ch core.ChunkID, blocks int) {
	d.t.Helper()
	const step = 64
	for b := 0; b < blocks; b += step {
		w := d.write(d.pg, ch, uint32(b)*core.BlockSize, bytes.Repeat([]byte{1}, step*core.BlockSize))
		if !d.answered(w, 5*sec) || d.reply(w).Status != StatusOK {
			d.t.Fatalf("write at block %d of %v answered %+v", b, ch, d.cl.replies[w])
		}
	}
}

func (d *shortRun) delete(ch core.ChunkID) { d.t.Helper(); d.punch(ch, 0, core.ChunkSize) }

func (d *shortRun) punch(ch core.ChunkID, off, n uint32) {
	d.t.Helper()
	_, e := d.table.entry(d.pg)
	w := d.update(PGFields{Epoch: d.table.Epoch, PG: d.pg, Interval: e.Interval}, ch, off, nil, n, nil)
	if !d.answered(w, 20*sec) || d.reply(w).Status != StatusOK {
		d.t.Fatalf("delete of %v answered %+v", ch, d.cl.replies[w])
	}
}

// persist writes data to the start of chunk ch as a client does, sending a refused write again, and
// fails the test unless it is OK within bound.
func (d *shortRun) persist(ch core.ChunkID, data []byte, bound core.Tick) {
	d.t.Helper()
	from := d.s.Time()
	w := d.write(d.pg, ch, 0, data)
	for retry := core.Tick(ClientRetryAfter); d.s.Time() < from+bound; {
		d.run(retry)
		rp, ok := d.cl.replies[w]
		if ok && final(rp.Status) {
			break
		}
		if ok {
			retry = min(2*retry, ClientRetryMax)
			d.resend(w, d.pg, ch, 0, data)
		}
	}
	if rp, ok := d.cl.replies[w]; !ok || rp.Status != StatusOK {
		d.t.Fatalf("%d s after it was sent the write is answered %v, %+v", bound/sec, ok, rp)
	}
}

// A member whose disk never gets room holds a client write to a chunk it lacks for a bounded time:
// its store, still refusing the copy copyShortAfter after it first did, says it is full, the
// detector marks it down, and the write is OK on the other members, never NoSpace. Nothing makes
// room, so with writes to the chunk going on the disk comes back only to be marked down again, ever more rarely.
func TestAWriteWaitingOnAMemberWithNoRoomIsAnsweredWithoutIt(t *testing.T) {
	t.Parallel()
	for _, record := range []uint64{3, 16} {
		t.Run(fmt.Sprintf("records of %d blocks", record), func(t *testing.T) {
			t.Parallel()
			d := newShortRun(t, noRoomSegments, record, false, false, 0)
			const bound = copyShortAfter + 3*fillHeld
			data, marks := bytes.Repeat([]byte{3}, core.BlockSize), d.marks()
			d.persist(d.missed, data, bound)
			if st, down := d.det.Down(3); !down || !st.Full {
				t.Fatalf("the write is OK with disk 3 down %v, %+v", down, st)
			}
			for end := d.s.Time() + 180*60*sec; d.s.Time() < end; d.run(20 * sec) {
				d.persist(d.missed, data, bound)
			}
			if n := d.marks() - marks; n > 12 {
				t.Fatalf("disk 3's mark changed %d times in 3 h with no room", n)
			}
		})
	}
}

// returnSegments is a disk whose primaries count room for a whole chunk on it once it holds no other.
const returnSegments = noRoomSegments + 3

// A disk marked down for having no room for a copy comes back by itself once its data is deleted,
// takes the deletes it missed and then the copy, whether it is a member or leads the PG, and whether the
// primaries know its room; the deletes reach it though a chunk it has no room for comes before them.
func TestADiskWithNoRoomReturnsOnceItsDataIsDeleted(t *testing.T) {
	t.Parallel()
	for _, own := range []bool{false, true} {
		for _, known := range []bool{false, true} {
			t.Run(fmt.Sprintf("primary %v, room known %v", own, known), func(t *testing.T) {
				t.Parallel()
				d := newShortRun(t, returnSegments, 16, known, own, 0)
				d.persist(d.missed, bytes.Repeat([]byte{3}, core.BlockSize), copyShortAfter+4*fillHeld)
				if _, down := d.det.Down(d.id); !down {
					t.Fatal("the disk is up after refusing the copy")
				}
				d.delete(d.old)
				d.wholeWithin(20 * 60 * sec)
			})
		}
	}
}

// A disk back from an outage takes the deletes it missed though the primary counts no room on it
// for the chunk it also missed, and then has the room for that chunk: it is never marked down.
func TestADiskWithNoRoomTakesTheDeletesItMissed(t *testing.T) {
	t.Parallel()
	for _, own := range []bool{false, true} {
		t.Run(fmt.Sprintf("primary %v", own), func(t *testing.T) {
			t.Parallel()
			d := newShortRun(t, returnSegments, 16, true, own, 1)
			marks := d.marks()
			d.wholeWithin(60 * sec)
			if n := d.marks() - marks; n != 0 {
				t.Fatalf("the disk's mark changed %d times", n)
			}
		})
	}
}

// The same for a chunk deleted in more punches than a peering reply reads: its copy frees room too, so the disk
// must not wait for that room before it takes the copy.
func TestADiskWithNoRoomTakesADeleteInManyPiecesItMissed(t *testing.T) {
	t.Parallel()
	for _, own := range []bool{false, true} {
		t.Run(fmt.Sprintf("primary %v", own), func(t *testing.T) {
			t.Parallel()
			newShortRun(t, returnSegments, 16, true, own, 32).wholeWithin(60 * 60 * sec)
		})
	}
}

// A disk that refuses the copy of a chunk it lacks stays up while its PG's other member is away, so the PG goes on taking
// writes to the chunks the disk holds; only those to the chunk it lacks wait, for the member's return.
func TestADiskWithNoRoomKeepsItsPGServingAtMinLive(t *testing.T) {
	t.Parallel()
	d := newShortRun(t, noRoomSegments, 16, true, false, 0)
	data := bytes.Repeat([]byte{3}, core.BlockSize)
	away := uint32(1)
	if d.primary(d.pg) == d.node(away) {
		away = 2
	}
	a := d.node(away)
	d.faulty[away] = true
	w := d.write(d.pg, d.missed, 0, data)
	cut := func(on bool) {
		others := []uint32{d.rcluster.auth.Node, d.rcluster.client.Node}
		for k := range d.reps {
			if k != a {
				others = append(others, uint32(k))
			}
		}
		for _, k := range others {
			if on {
				d.s.Partition(uint32(a), k, false)
			} else {
				d.s.Heal(uint32(a), k)
			}
		}
	}
	cut(true)
	d.cut = map[int]bool{a: true}
	d.run(NodeDownAfter + 5*sec)
	marks := d.marks()
	for i := range 60 {
		d.persist(d.old, data, 5*sec)
		d.run(sec)
		if rp, ok := d.cl.replies[w]; ok && final(rp.Status) {
			t.Fatalf("%d s on, the write to the chunk the disk lacks is answered %+v", i, rp)
		} else if ok {
			d.resend(w, d.pg, d.missed, 0, data)
		}
	}
	if !d.reps[d.small].Store().CopyShort() || d.marks() != marks {
		t.Fatalf("after 60 s the disk is short of room %v, and its mark changed %d times", d.reps[d.small].Store().CopyShort(), d.marks()-marks)
	}
	cut(false)
	delete(d.cut, a)
	d.call(a, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetTable(ctx, d.table, out) })
	d.persist(d.missed, data, SlowDiskWindow+copyShortAfter+4*fillHeld)
}

// wholeWithin fails the test unless within limit the disk is up and lacks neither chunk, with old's
// blocks freed.
func (d *shortRun) wholeWithin(limit core.Tick) {
	d.t.Helper()
	st := d.reps[d.small].Store
	for end := d.s.Time() + limit; ; d.run(sec) {
		ds, down := d.det.Down(d.id)
		if !down && d.listed(d.small, d.missed).ListedIn == 0 && d.listed(d.small, d.old).ListedIn == 0 && st().Fill() < core.BlocksPerChunk+2*smallSegmentBlocks {
			return
		}
		if d.s.Time() > end {
			d.t.Fatalf("%d s later the disk is down %v, %+v, holds %d blocks and lists the chunk it missed in %d and the deleted one in %d",
				limit/sec, down, ds, st().Fill(), d.listed(d.small, d.missed).ListedIn, d.listed(d.small, d.old).ListedIn)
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
