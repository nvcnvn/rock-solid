package chunkstore

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// formerFaultRun is formerSourceRun with hooks: before runs once the members restarted, ahead of the removal; after
// runs once the removal's interval activated (disk 4 cut off from the primary unless heard), before the cut heals.
func formerFaultRun(t *testing.T, heard bool, before, after func(c *rcluster, p uint32)) (*rcluster, Status, byte) {
	tbl := rtable(1, 2)
	tbl.Pools[0].PGs[0].Members = append(tbl.Pools[0].PGs[0].Members, Member{Disk: 4, Leaving: true})
	c := newRCluster(t, tbl)
	ch := chunkIn(pg0, 1, 0)
	id := c.write(pg0, ch, 0, bytes.Repeat([]byte{7}, core.BlockSize))
	c.until(id)
	if rp := c.reply(id); rp.Status != StatusOK {
		t.Fatalf("the write answered %+v", rp)
	}
	for d := range 3 {
		c.rotAt(d, ch, 0, sim.DamageRead)
	}
	for d := range uint32(3) {
		c.s.Crash(d, func(int, int, core.LBA) bool { return false })
		c.s.Restart(d)
	}
	for d := range 3 {
		for i := 0; !c.s.Node(uint32(d)).Up() || c.reps[d].Store().phase != serving; i++ {
			if i > 1_000_000 || !c.step() {
				t.Fatalf("disk %d never served again", d+1)
			}
		}
	}
	p := uint32(c.primary(pg0))
	if before != nil {
		before(c, p)
	}
	if !heard {
		c.s.Partition(p, 3, false)
	}
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 2)
		_, e := t.entry(pg0)
		e.Members = e.Members[:3]
	}), true)
	c.runFor(2 * RetryAfter)
	if l := c.reps[p].lead(pg0); l < 0 || !c.reps[p].leads[l].active {
		t.Fatal("the removal's interval did not activate")
	}
	if after != nil {
		after(c, p)
	}
	if !heard {
		c.s.Heal(p, 3)
	}
	c.runFor(2 * RetryAfter)
	grantAsked(c)
	id = c.read(pg0, ch, 0, 1, c.primary(pg0))
	c.until(id)
	rp := c.reply(id)
	if rp.Status != StatusOK {
		return c, rp.Status, 0
	}
	return c, rp.Status, c.cl.data[id][0]
}

// The former's copy rotted too: the read returns no wrong bytes, and the chunk is unfound.
func TestAFormerRottedTooLeavesTheChunkUnfound(t *testing.T) {
	t.Parallel()
	ch := chunkIn(pg0, 1, 0)
	_, st, b := formerFaultRun(t, true, func(c *rcluster, _ uint32) { c.rotAt(3, ch, 0, sim.DamageRead) }, nil)
	if st == StatusOK {
		t.Fatalf("a rotted former served: byte %#x", b)
	}
}

// The former is formatted again under its old ID while cut off: it answers with version 0, so the chunk is unfound and
// nothing wrong is served.
func TestAFormerFormattedAgainLeavesTheChunkUnfound(t *testing.T) {
	t.Parallel()
	_, st, b := formerFaultRun(t, false, nil, func(c *rcluster, _ uint32) {
		c.logs[3], c.reformat[3] = 0xf0f0, true
		c.onFormat = func(int) uint32 { return 4 }
		c.s.CrashRandom(3)
		c.s.Restart(3)
		for i := 0; !c.s.Node(3).Up() && c.step() && i < 1_000_000; i++ {
		}
	})
	if st == StatusOK {
		t.Fatalf("a former formatted again served: byte %#x", b)
	}
}

// The former crashes while cut off, after the removal's interval activated, and comes back with the write gated, as it
// persists no later decision of the PG: recovery reads it at that version, and with formerGatedNoSource reads its live
// map, which lacks it.
func TestAFormerThatRestartedIsReadAtItsGatedVersion(t *testing.T) {
	t.Parallel()
	for _, plant := range []bool{false, true} {
		_, st, b := formerFaultRun(t, false, func(c *rcluster, _ uint32) {
			plantAll(c, func(p *replicaPlants) { p.formerGatedNoSource = plant })
		}, func(c *rcluster, _ uint32) {
			c.s.Crash(3, func(int, int, core.LBA) bool { return false })
			c.s.Restart(3)
			for i := 0; (!c.s.Node(3).Up() || c.reps[3].Store().phase != serving) && c.step() && i < 1_000_000; i++ {
			}
		})
		if served := st == StatusOK && b == 7; served == plant {
			t.Errorf("formerGatedNoSource %v: the former back after a crash: status %v, byte %#x", plant, st, b)
		}
	}
}

// Disk 1 leads the PG and is cut off with a later write in flight, which it alone logged; the PG leaves it, and the acknowledged
// write rots on both members, which restart. Disk 1 holds the later write gated and maps the acknowledged one, so recovery
// reads that from it (#406); with formerNewestOnly it answers no read of the chunk.
func TestAFormerServesTheVersionItMapsUnderAGatedOne(t *testing.T) {
	t.Parallel()
	for _, plant := range []bool{false, true} {
		tbl := rtable(1, 2)
		c := newRCluster(t, tbl)
		plantAll(c, func(p *replicaPlants) { p.formerNewestOnly = plant })
		ch, old := chunkIn(pg0, 1, 0), c.primary(pg0)
		id := c.write(pg0, ch, 0, bytes.Repeat([]byte{7}, core.BlockSize))
		c.until(id)
		if rp := c.reply(id); rp.Status != StatusOK {
			t.Fatalf("the write answered %+v", rp)
		}
		c.runFor(RetryAfter)
		_, e := tbl.entry(pg0)
		others := slices.DeleteFunc(slices.Clone(e.Members), func(m Member) bool { return m.Disk == c.reps[old].cfg.Disk })
		for _, m := range others {
			c.s.Partition(uint32(old), m.Disk-1, false)
		}
		c.write(pg0, ch, 0, bytes.Repeat([]byte{9}, core.BlockSize))
		c.runFor(5_000)
		for _, m := range others {
			c.rotAt(int(m.Disk-1), ch, 0, sim.DamageRead)
			c.s.Crash(m.Disk-1, func(int, int, core.LBA) bool { return false })
			c.s.Restart(m.Disk - 1)
		}
		c.publish(c.next(func(t *Table) {
			setInterval(t, pg0, 2)
			_, e := t.entry(pg0)
			e.Members = others
		}), true)
		c.runFor(2 * RetryAfter)
		st := c.reps[old].Store()
		if x, _ := st.Index().Chunk(testPool, ch); x.Whole != MakeVersion(1, 1) || gatedWhole(st, PoolChunk{testPool, ch}) != MakeVersion(1, 2) {
			t.Fatalf("disk %d has %+v, want the first write mapped under the second gated", old+1, x)
		}
		for _, m := range others {
			c.s.Heal(uint32(old), m.Disk-1)
		}
		c.runFor(4 * RetryAfter)
		grantAsked(c)
		id = c.read(pg0, ch, 0, 1, c.primary(pg0))
		c.until(id)
		rp := c.reply(id)
		if served := rp.Status == StatusOK && c.cl.data[id][0] == 7; served == plant {
			t.Errorf("formerNewestOnly %v: the acknowledged write reads back as status %v", plant, rp.Status)
		}
	}
}

// The PG leaves a disk that maps the first write under a second one it holds gated, which every member holds and peering
// keeps: the old primary, which never heard their answers, so that a retry is answered OK by the next one, or a member back
// from a restart or an index rebuild, though a client heard OK. The second write rots on both members left. Recovery reads
// it from the former and never the first; a former that answers with what it maps, to a primary that takes any version,
// brings the first back.
func TestAFormerNeverServesWhatItMapsUnderAKeptWrite(t *testing.T) {
	t.Parallel()
	for _, former := range []string{"primary", "restarted", "rebuilt"} {
		for _, plant := range []bool{false, true} {
			tbl := rtable(1, 2)
			c := newRCluster(t, tbl)
			c.conformBegin()
			plantAll(c, func(p *replicaPlants) { p.formerGatedNoSource, p.sourceUnproven = plant, plant })
			ch, f := chunkIn(pg0, 1, 0), c.primary(pg0)
			if former != "primary" {
				f = (f + 1) % 3
			}
			c.until(c.write(pg0, ch, 0, bytes.Repeat([]byte{7}, core.BlockSize)))
			c.runFor(RetryAfter)
			_, e := tbl.entry(pg0)
			members := slices.DeleteFunc(slices.Clone(e.Members), func(m Member) bool { return m.Disk == c.reps[f].cfg.Disk })
			if former == "primary" {
				for _, m := range members {
					c.s.Partition(m.Disk-1, uint32(f), true)
				}
			}
			id := c.write(pg0, ch, 0, bytes.Repeat([]byte{9}, core.BlockSize))
			if former == "primary" {
				c.runFor(5_000)
			} else if c.until(id); c.reply(id).Status != StatusOK {
				t.Fatalf("the second write answered %+v", c.reply(id))
			}
			for _, m := range members {
				c.s.Partition(uint32(f), m.Disk-1, false)
			}
			switch former {
			case "restarted":
				c.s.Crash(uint32(f), func(int, int, core.LBA) bool { return true })
				c.s.Restart(uint32(f))
			case "rebuilt":
				c.rebuildIndex(f)
			}
			for _, m := range members {
				c.rotAt(int(m.Disk-1), ch, 0, sim.DamageRead)
				c.s.Crash(m.Disk-1, func(int, int, core.LBA) bool { return true })
				c.s.Restart(m.Disk - 1)
			}
			c.publish(c.next(func(t *Table) {
				setInterval(t, pg0, 2)
				_, e := t.entry(pg0)
				e.Members = members
			}), true)
			c.runFor(2 * RetryAfter)
			st := c.reps[f].Store()
			if x, _ := st.Index().Chunk(testPool, ch); x.Whole >= MakeVersion(1, 2) || gatedWhole(st, PoolChunk{testPool, ch}) != MakeVersion(1, 2) {
				t.Fatalf("%s: the former has %+v, want the second write gated", former, x)
			}
			for _, m := range members {
				c.s.Heal(uint32(f), m.Disk-1)
			}
			c.runFor(4 * RetryAfter)
			grantAsked(c)
			status, data := readBlock(c, ch)
			if ok := status == StatusOK && data[0] == 9; ok == plant {
				t.Errorf("%s, planted %v: read status %v, bytes %v, want the second write only unplanted", former, plant, status, data[:min(1, len(data))])
			}
			conformWrite(t, "former-kept-"+former+map[bool]string{true: "-plant"}[plant], c)
		}
	}
}

// The decision counts the primary's and disk 2's silently rotted copies as sources and lists the chunk on disk 3, which
// restarted; both reads fail their checksum, so no member can serve it. The one former, disk 4, is cut off for good (a
// dead disk is the usual reason for a move). The chunk turns unfound, and a write to it is answered so, not held while
// recovery waits on the former.
func TestAnUnreachableFormerStillLetsTheChunkTurnUnfound(t *testing.T) {
	t.Parallel()
	for _, formerNoSource := range []bool{true, false} {
		tbl := rtable(1, 2)
		tbl.Pools[0].PGs[0].Members = append(tbl.Pools[0].PGs[0].Members, Member{Disk: 4, Leaving: true})
		c := newRCluster(t, tbl)
		c.replicaPlants.formerNoSource = formerNoSource
		for _, r := range c.reps {
			r.plant.formerNoSource = formerNoSource
		}
		ch := chunkIn(pg0, 1, 0)
		id := c.write(pg0, ch, 0, bytes.Repeat([]byte{7}, core.BlockSize))
		c.until(id)
		if rp := c.reply(id); rp.Status != StatusOK {
			t.Fatalf("the write answered %+v", rp)
		}
		for d := range 3 {
			c.rotAt(d, ch, 0, sim.DamageRead)
		}
		c.s.Crash(2, func(int, int, core.LBA) bool { return false })
		c.s.Restart(2)
		for i := 0; !c.s.Node(2).Up() || c.reps[2].Store().phase != serving; i++ {
			if i > 1_000_000 || !c.step() {
				t.Fatal("disk 3 never served again")
			}
		}
		p := uint32(c.primary(pg0))
		c.s.Partition(p, 3, false)
		c.publish(c.next(func(t *Table) {
			setInterval(t, pg0, 2)
			_, e := t.entry(pg0)
			e.Members = e.Members[:3]
		}), true)
		c.runFor(4 * RetryAfter)
		grantAsked(c)
		n, _ := c.reps[p].Unfound(pg0)
		w := c.write(pg0, ch, 0, bytes.Repeat([]byte{9}, core.BlockSize))
		c.runFor(4 * RetryAfter)
		grantAsked(c)
		rp, ok := c.cl.replies[w]
		if n == 0 || !ok || rp.Status != StatusUnfound {
			t.Errorf("formerNoSource %v: %d chunks unfound; a write to the chunk answered %v (%+v)", formerNoSource, n, ok, rp)
		}
	}
}

// The removal's interval activates without hearing disk 4, and one more interval of the same members, as a restart asks
// for, starts before the cut heals. Disk 4 still holds the write whole, and the table names it until an interval recovers,
// so the write reads back, and disk 4 is forgotten once it was copied (#334).
func TestAFormerAfterOneMoreIntervalIsStillRead(t *testing.T) {
	t.Parallel()
	run := func(forget bool) (*rcluster, Status, byte) {
		return formerFaultRun(t, false, func(c *rcluster, _ uint32) {
			c.replicaPlants.forgetLeftAtActivation = forget
			for _, r := range c.reps {
				r.plant.forgetLeftAtActivation = forget
			}
		}, func(c *rcluster, _ uint32) {
			c.publish(c.next(func(t *Table) { setInterval(t, pg0, 3) }), true)
			c.runFor(2 * RetryAfter)
		})
	}
	c, st, b := run(false)
	if st != StatusOK || b != 7 {
		t.Fatalf("after one more interval: status %v, byte %#x", st, b)
	}
	if _, e := c.table.entry(pg0); !e.Names(4) {
		t.Fatalf("the table forgot disk 4 before the interval recovered: %+v", e)
	}
	c.publish(c.next(func(*Table) {}), true)
	if _, e := c.table.entry(pg0); !e.Recovered || e.Names(4) {
		t.Fatalf("the table still names disk 4 after the interval recovered: %+v", e)
	}
	if _, st, _ := run(true); st == StatusOK {
		t.Fatal("with forgetLeftAtActivation the write still reads back")
	}
}

// Every member's copy of X rots, and the disk that holds it whole left the PG last, after others it left before and never
// recovered from. A lead reads each of them (up to maxFormers), so X reads back.
func TestAFormerPastManyOthersIsStillRead(t *testing.T) {
	const others = 12
	last := uint32(4 + others)
	tbl := rtable(1, 2)
	e := &tbl.Pools[0].PGs[0]
	e.Members = append(e.Members, Member{Disk: last, Leaving: true})
	c := newRCluster(t, tbl)
	ch := chunkIn(pg0, 1, 0)
	id := c.write(pg0, ch, 0, bytes.Repeat([]byte{7}, core.BlockSize))
	c.until(id)
	if rp := c.reply(id); rp.Status != StatusOK {
		t.Fatalf("the write answered %+v", rp)
	}
	c.settle()
	for d := range 3 {
		c.rotAt(d, ch, 0, sim.DamageRead)
		c.s.Crash(uint32(d), func(int, int, core.LBA) bool { return false })
		c.s.Restart(uint32(d))
	}
	for d := range 3 {
		for i := 0; !c.s.Node(uint32(d)).Up() || c.reps[d].Store().phase != serving; i++ {
			if i > 1_000_000 || !c.step() {
				t.Fatalf("disk %d never served again", d+1)
			}
		}
	}
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 2)
		_, e := t.entry(pg0)
		e.Members = e.Members[:3]
		for d := uint32(4); d < last; d++ {
			e.Left = append(e.Left, d)
		}
	}), true)
	st, b := readBlock(c, ch)
	for i := 0; i < 2*others && st != StatusOK; i++ {
		c.runFor(RetryAfter)
		grantAsked(c)
		st, b = readBlock(c, ch)
	}
	if st != StatusOK || b[0] != 7 {
		t.Errorf("with %d other disks left before, X on disk %d reads as status %v", others, last, st)
	}
}

// A PG that left disk 9, and did not recover since, starts one more interval: the table still names disk 9, which may hold the
// last whole copy of a chunk.
func TestAnotherIntervalKeepsTheDisksLeftBefore(t *testing.T) {
	var disks []Disk
	for id := uint32(1); id <= 4; id++ {
		disks = append(disks, Disk{ID: id, Node: id, Blocks: 1 << 28})
	}
	in := Inputs{Now: 1, Pools: []PoolInputs{{ID: 1, Pool: Pool{Replicas: 3, MinLive: 2, PGCount: 1}, Disks: disks}}}
	tbl, _, _ := Next(&Table{}, &in)
	tbl.Pools[0].PGs[0].Left = []uint32{9}
	in.Asks = []PGInterval{{core.PGID{Pool: 1}, tbl.Pools[0].PGs[0].Interval}}
	next, _, _ := Next(&tbl, &in)
	e := next.Pools[0].PGs[0]
	if e.Interval == tbl.Pools[0].PGs[0].Interval {
		t.Fatalf("no new interval: %+v", e)
	}
	if !slices.Contains(e.Left, 9) {
		t.Errorf("the next interval forgot disk 9: left %v", e.Left)
	}
}
