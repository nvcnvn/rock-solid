package chunkstore

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
)

// Chunk a's 2.1 writes blocks 0 to 599 and 2.2 block 0 alone; decision 3 keeps both. The record with 2.1's last blocks then rots, or, with torn, 2.2's does
// at the end of the log, which reads as a write that a power cut tore. The first start holds the chunk in doubt. A write of another PG, still undecided, lies
// between 2.1 and 2.2, so the second start reads the log from there: it meets decision 3 again, and no lost record. The disk must report its copy as it did
// after the first start. Only a decision made since then ends the doubt, after a restart too.
func TestASecondStartKeepsTheDoubtOfAChunk(t *testing.T) {
	t.Parallel()
	for _, torn := range []bool{false, true} {
		h := newHarnessOn(t, testConfig(), slotSeedGeometry)
		for _, i := range []string{invReplay, invAcked, invReads, invVersions, invUsage, invPools, invRebuild, invMove, invPunched, invSlots} {
			h.inv.Off(i)
		}
		a := chunk(2)
		pg := core.PGIndexOf(a.Hash(), 2)
		last := func() core.LBA {
			o := &h.s.ops[h.s.chunks[h.s.chunkOf[PoolChunk{testPool, a}]].pending[0]]
			return o.items[len(o.items)-1].lba
		}
		h.sync(h.memberWrite(a, 0, 600, MakeVersion(1, 1), 0x11))
		h.sync(h.persist(0, 2, 2, nil))
		h.sync(h.persist(1, 2, 2, nil))
		h.gated(a, 0, fill(600*core.BlockSize, 0xbb), 2)
		h.settle()
		lost := last()
		h.gated(otherPG(a), 0, fill(core.BlockSize, 0x77), 2)
		h.settle()
		h.gated(a, 0, fill(core.BlockSize, 0xaa), 2)
		h.settle()
		h.sync(h.persist(pg, 2, 3, nil))
		h.settleChunk(a, MakeVersion(2, 2))
		if torn {
			h.gated(a, 0, fill(core.BlockSize, 0xcc), 3)
			h.settle()
			h.disk.FlipBit(last()+1, 60, 1)
		} else {
			h.sync(h.write(chunk(1), 0, fill(core.BlockSize, 1), 0))
			disklogtest.RotHeader(h.disk, lost, 60, 1)
		}
		report := func() (r ChunkPeer) {
			ps, _ := h.peerState(pg, 2)
			for _, p := range ps {
				if p.Chunk == a {
					r = p
				}
			}
			return r
		}
		restart(h)
		first := report()
		if first.Doubt == 0 || h.s.LostPG(testPool, pg, 2) == torn {
			t.Fatalf("torn %v: the first start reports %+v, its group lost %v", torn, first, h.s.LostPG(testPool, pg, 2))
		}
		h.checkpointed()
		restart(h)
		if h.s.LostLSN() != 0 {
			t.Fatal("the second start reads the lost record again")
		}
		if p := report(); p.Whole != first.Whole || p.Doubt != first.Doubt || p.Listed {
			t.Errorf("torn %v: the first start reports %+v, the second %+v; block 599, which 2.1 wrote as bb, reads %x", torn, first, p, h.block(a, 599, 0)[0])
		}
		h.sync(h.persist(pg, 2, 4, []ChunkVersion{{Chunk: a, Version: MakeVersion(2, 2)}}))
		for range 2 {
			if p := report(); p.Doubt != 0 || !p.Listed {
				t.Errorf("torn %v: after decision 4, which lists the chunk, the disk reports %+v", torn, p)
			}
			restart(h)
		}
	}
}

// As TestASecondStartKeepsTheDoubtOfAChunk in a group of three: a member's disk loses the record with the end of an acknowledged write, and the member starts
// twice before the group's next interval. The interval's peering lists the chunk for it and recovery refills it, so that the disk holds the write again.
func TestADiskStartedTwicePastALostRecordIsRefilled(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	pg1, pg2 := core.PGID{Pool: testPool, Index: 1}, core.PGID{Pool: testPool, Index: 2}
	a, g, w := chunkIn(pg0, 4, 0), chunkIn(pg1, 4, 0), chunkIn(pg2, 4, 0)
	const m, last = 1, 599 // node 1 leads PG 1 and is a member of the others
	c.writeWhole(pg0, a, 0, last+1, 0x11)
	c.nextInterval()
	c.writeWhole(pg0, a, 0, last+1, 0xbb)
	e, ok := c.reps[m].Store().Index().Lookup(testPool, a, last)
	if first, _ := c.reps[m].Store().Index().Lookup(testPool, a, 0); !ok || first.Header == e.Header {
		t.Fatal("the member logged the write in one record")
	}
	// No member's answer reaches node 1 as PG 1's primary, so its write stays undecided.
	c.drop = func(_ int, x *core.Action) bool {
		return x.Kind == core.ActNetSend && x.Peer.Node == m && x.Msg.Len >= headSize && Kind(x.Msg.Body[1]) == KindAck
	}
	c.write(pg1, g, 0, bytes.Repeat([]byte{0x77}, core.BlockSize))
	c.settle()
	c.writeWhole(pg0, a, 0, 1, 0xaa)
	c.nextInterval()
	c.writeWhole(pg2, w, 0, 1, 1)
	start := func() {
		c.s.Crash(m, func(int, int, core.LBA) bool { return false })
		c.s.Restart(m)
		c.settle()
		if st := c.reps[m].Store(); !st.Serving() {
			t.Fatalf("the member does not serve: %v", st.Err())
		}
	}
	disklogtest.RotHeader(c.s.Node(m).Disk(0), e.Header, 60, 1)
	start()
	st := c.reps[m].Store()
	if st.LostLSN() == 0 || st.Whole(testPool, a) != 0 {
		t.Fatalf("the first start passed lost record %d and holds the chunk whole at %#x", st.LostLSN(), st.Whole(testPool, a))
	}
	c.publish(c.next(func(t *Table) { setInterval(t, pg2, 2) }), true)
	c.settle()
	for i := range 3 {
		c.call(m, func(ctx *core.Context, r *Replica, _ *ReplicaOutput) { r.st.beginCheckpoint(ctx, true, &r.sout) })
		for range 60 {
			c.writeWhole(pg2, w, 0, 64, byte(i+1))
		}
	}
	start()
	if lsn := c.reps[m].Store().LostLSN(); lsn != 0 {
		t.Fatalf("the second start reads the log from before lost record %d", lsn)
	}
	c.nextInterval()
	c.runFor(10_000_000)
	c.blockIs(m, a, last, 0xbb)
	c.blockIs(m, a, 0, 0xaa)
}
