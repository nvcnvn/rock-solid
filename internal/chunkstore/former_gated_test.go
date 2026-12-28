package chunkstore

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// readBlock reads block 0 of ch from the primary, returning its status and bytes.
func readBlock(c *rcluster, ch core.ChunkID) (Status, []byte) {
	id := c.read(pg0, ch, 0, core.BlockSize, c.primary(pg0))
	c.until(id)
	rp := c.reply(id)
	return rp.Status, c.cl.data[id]
}

// grantAsked publishes the next interval of PG 0, as the metastore would, if its primary asks for one, as it does once it has a copy
// of a version its decision left unfound and never served.
func grantAsked(c *rcluster) {
	r := c.reps[c.primary(pg0)]
	if l := r.lead(pg0); l >= 0 && r.leads[l].asking {
		c.nextInterval()
		c.runFor(2 * RetryAfter)
	}
}

// gatedFormerRun writes each of writes (block offset, blocks, byte) to the chunk on all four disks, rots the last write's first block on
// the three members, restarts them, removes the former (disk 4) while it is cut off from the primary, then restarts the
// former, which gates every write, and calls rot with the LBA disk 4 stored block 0 at, before the cut heals.
func gatedFormerRun(t *testing.T, writes [][3]int, rot func(c *rcluster, lba core.LBA)) (*rcluster, core.ChunkID) {
	c, ch, _ := gatedFormerRunIDs(t, writes, writes[len(writes)-1][0], rot)
	return c, ch
}

// gatedFormerRunIDs is gatedFormerRun rotting block rotted on the members and returning the writes' request IDs too; a
// write of byte 0 is a punch.
func gatedFormerRunIDs(t *testing.T, writes [][3]int, rotted int, rot func(c *rcluster, lba core.LBA)) (*rcluster, core.ChunkID, []core.RequestID) {
	var ids []core.RequestID
	tbl := rtable(1, 2)
	tbl.Pools[0].PGs[0].Members = append(tbl.Pools[0].PGs[0].Members, Member{Disk: 4, Leaving: true})
	c := newRCluster(t, tbl)
	ch := chunkIn(pg0, 1, 0)
	for _, w := range writes {
		var data []byte
		if w[2] != 0 {
			data = bytes.Repeat([]byte{byte(w[2])}, w[1]*core.BlockSize)
		}
		id := c.update(c.pgFields(pg0), ch, uint32(w[0]*core.BlockSize), data, uint32(w[1]*core.BlockSize), nil)
		ids = append(ids, id)
		c.until(id)
		if rp := c.reply(id); rp.Status != StatusOK {
			t.Fatalf("write %v answered %+v", w, rp)
		}
	}
	for d := range 3 {
		c.rotAt(d, ch, uint16(rotted), sim.DamageRead)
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
	c.s.Partition(p, 3, false)
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 2)
		_, e := t.entry(pg0)
		e.Members = e.Members[:3]
	}), true)
	c.runFor(2 * RetryAfter)
	lba := c.storedAt(3, ch, 0)
	c.s.Crash(3, func(int, int, core.LBA) bool { return false })
	c.s.Restart(3)
	for i := 0; (!c.s.Node(3).Up() || c.reps[3].Store().phase != serving) && c.step() && i < 1_000_000; i++ {
	}
	if rot != nil {
		rot(c, lba)
	}
	c.s.Heal(p, 3)
	c.runFor(2 * RetryAfter)
	grantAsked(c)
	return c, ch, ids
}

// The gated copy rots after the former's restart, silently or loudly: the gated read must serve no bytes, as no disk
// holds the write whole.
func TestAGatedFormerWithARottedCopyServesNoBytes(t *testing.T) {
	t.Parallel()
	for _, effect := range []sim.FaultEffect{0, sim.DamageRead} {
		c, ch := gatedFormerRun(t, [][3]int{{0, 1, 7}}, func(c *rcluster, lba core.LBA) {
			if effect == 0 {
				c.s.Node(3).Disk(0).FlipBit(lba, 100, 1)
			} else {
				c.s.Node(3).Disk(0).StickyBad(lba, lba, effect)
			}
		})
		if st, b := readBlock(c, ch); st == StatusOK {
			t.Errorf("effect %v: a rotted gated former served: whole 7s %v", effect, bytes.Equal(b, bytes.Repeat([]byte{7}, core.BlockSize)))
		}
	}
}

// Two gated writes overlap: the image at the newest is the later write over what the earlier left, block by block.
func TestAGatedFormerServesOverlappingWritesWhole(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		writes [][3]int
		want   [2]byte
	}{
		{[][3]int{{0, 2, 5}, {0, 1, 7}}, [2]byte{7, 5}},
		{[][3]int{{0, 2, 5}, {1, 1, 7}}, [2]byte{5, 7}},
		{[][3]int{{0, 2, 5}, {1, 1, 0}, {0, 1, 7}}, [2]byte{7, 0}},
	} {
		c, ch := gatedFormerRun(t, tc.writes, nil)
		id := c.read(pg0, ch, 0, 2*core.BlockSize, c.primary(pg0))
		c.until(id)
		want := append(bytes.Repeat([]byte{tc.want[0]}, core.BlockSize), bytes.Repeat([]byte{tc.want[1]}, core.BlockSize)...)
		if rp := c.reply(id); rp.Status != StatusOK || !bytes.Equal(c.cl.data[id], want) {
			d := append(c.cl.data[id], make([]byte, 2*core.BlockSize)...)
			t.Errorf("writes %v: read %v, %d bytes, blocks start %v", tc.writes, rp.Status, len(c.cl.data[id]), []byte{d[0], d[core.BlockSize]})
		}
	}
}

// The same with the former's live copy (no restart), silent rot: no bytes served.
func TestAFormerWithASilentlyRottedCopyServesNoBytes(t *testing.T) {
	t.Parallel()
	ch := chunkIn(pg0, 1, 0)
	c, _, _ := formerFaultRun(t, true, func(c *rcluster, _ uint32) { c.rotAt(3, ch, 0, 0) }, nil)
	if st, b := readBlock(c, ch); st == StatusOK {
		t.Errorf("a silently rotted former served: whole 7s %v", bytes.Equal(b, bytes.Repeat([]byte{7}, core.BlockSize)))
	}
}

// B1's unreachable former comes back after a write to the chunk was answered unfound: recovery reads it, the chunk is
// found again, and a read returns the kept write, never the one answered unfound.
func TestAFormerBackAfterAnUnfoundWriteServesTheKeptVersion(t *testing.T) {
	t.Parallel()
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
	w := c.write(pg0, ch, 0, bytes.Repeat([]byte{9}, core.BlockSize))
	c.runFor(4 * RetryAfter)
	if rp, ok := c.cl.replies[w]; !ok || rp.Status != StatusUnfound {
		t.Fatalf("the write answered %v %+v", ok, rp)
	}
	c.s.Heal(p, 3)
	c.runFor(4 * RetryAfter)
	if n, _ := c.reps[p].Unfound(pg0); n != 0 {
		t.Errorf("%d chunks still unfound with the former back", n)
	}
	if st, b := readBlock(c, ch); st != StatusOK || !bytes.Equal(b, bytes.Repeat([]byte{7}, core.BlockSize)) {
		t.Errorf("read answered %v, byte %v", st, b[:min(1, len(b))])
	}
}

// The former's gated copy of the kept version is torn: of a two-block write, replay kept the entry of the first block
// only, the crash losing the rest (as replay keeps a torn tail's). The gated read must not serve the copy as the kept
// version, whose second block the live map lacks.
func TestATornGatedFormerServesNoBytes(t *testing.T) {
	t.Parallel()
	c, ch := gatedFormerRun(t, [][3]int{{0, 2, 7}}, func(c *rcluster, _ core.LBA) {
		st := c.reps[3].Store()
		for _, oi := range st.chunks[st.chunkOf[PoolChunk{testPool, chunkIn(pg0, 1, 0)}]].pending {
			o := &st.ops[oi]
			for j := range o.items {
				if e := &o.items[j].entry; e.Kind == disklog.EntryWrite {
					e.Count, o.torn = 1, true
				}
			}
		}
	})
	id := c.read(pg0, ch, 0, 2*core.BlockSize, c.primary(pg0))
	c.until(id)
	if rp := c.reply(id); rp.Status == StatusOK && !bytes.Equal(c.cl.data[id], bytes.Repeat([]byte{7}, 2*core.BlockSize)) {
		t.Errorf("a torn gated former served blocks starting %#x %#x", c.cl.data[id][0], c.cl.data[id][core.BlockSize])
	}
}

// After recovery from the gated former, a new write lands and then the first write's retry arrives: it must be
// answered as the write it repeats, not applied again over the new one.
func TestAGatedFormersWriterRecordsStopARetryReapplying(t *testing.T) {
	t.Parallel()
	c, ch, ids := gatedFormerRunIDs(t, [][3]int{{0, 1, 7}}, 0, nil)
	if st, _ := readBlock(c, ch); st != StatusOK {
		t.Fatalf("the chunk read %v", st)
	}
	w := c.write(pg0, ch, 0, bytes.Repeat([]byte{9}, core.BlockSize))
	c.until(w)
	if rp := c.reply(w); rp.Status != StatusOK {
		t.Fatalf("the new write answered %+v", rp)
	}
	c.resend(ids[0], pg0, ch, 0, bytes.Repeat([]byte{7}, core.BlockSize))
	c.until(ids[0])
	if st, b := readBlock(c, ch); st != StatusOK || b[0] != 9 {
		t.Errorf("after the retry the chunk read %v, byte %#x", st, append(b, 0)[0])
	}
}
