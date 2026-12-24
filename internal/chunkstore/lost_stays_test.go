package chunkstore

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A record a replay passed as lost stays lost, though its header reads well at the next start, as a decaying sector's
// may. X is acknowledged on disks 1, 2 and 3. A power cut finds Y, over X, and W, to another chunk, on disk 2 alone,
// neither acknowledged. Disk 2 cannot read Y's header as it starts, so interval 2 is decided without Y: reads return X, and
// Z is acknowledged on the next block. Once disk 2 has restarted with Y's header sound, X and Z read the same whichever
// disk leads (#405).
func TestARecordPassedAsLostStaysLost(t *testing.T) {
	for _, unreadable := range []bool{false, true} {
		name := "damaged"
		if unreadable {
			name = "unreadable"
		}
		t.Run(name, func(t *testing.T) {
			tbl := rtable(1, 2)
			tbl.Pools[0].Replicas = 3
			tbl.Pools[0].PGs[0].Members = []Member{{Disk: 1}, {Disk: 2}, {Disk: 3}}
			c := newRCluster(t, tbl)
			ch := chunkIn(pg0, 1, 0)
			lostDroppedWrite(c, ch, 0, 7)
			for _, n := range []uint32{0, 2} {
				c.s.Node(n).Disk(0).Hang(true)
			}
			for _, w := range []core.ChunkID{ch, chunkIn(pg0, 1, 1)} {
				was := c.listed(1, w).Whole
				id := c.write(pg0, w, 0, bytes.Repeat([]byte{8}, core.BlockSize))
				for c.listed(1, w).Whole == was {
					if !c.step() {
						t.Fatal("disk 2 never held the write")
					}
				}
				if _, ok := c.cl.replies[id]; ok {
					t.Fatal("a write only disk 2 holds was answered")
				}
			}
			e, ok := c.reps[1].Store().Index().Lookup(testPool, ch, 0)
			if !ok || e.Header == 0 {
				t.Fatal("disk 2 maps no record of Y")
			}

			disk, bad := c.s.Node(1).Disk(0), true
			if unreadable {
				disk.Inject(sim.Fault{Effect: sim.FailIO, When: func(op sim.DiskOp, _ *core.Rand) bool { return bad && covers(op, e.Header) }})
			} else {
				disklogtest.RotHeader(disk, e.Header, 24, 0x10)
			}
			damaged := disk.Read(e.Header, 1)
			restart := func(ns ...uint32) {
				for _, n := range ns {
					c.s.Crash(n, func(int, int, core.LBA) bool { return false })
					c.s.Node(n).Disk(0).Hang(false)
					c.s.Restart(n)
				}
			}
			restart(0, 1, 2)
			lostDroppedInterval(c, 2, Member{Disk: 1}, Member{Disk: 2}, Member{Disk: 3})
			if st, b := readBlock(c, ch); st != StatusOK || b[0] != 7 {
				t.Fatalf("interval 2 reads block 0 as status %v, byte %v; want X's 7", st, b[:min(1, len(b))])
			}
			lostDroppedWrite(c, ch, 1, 5)

			bad = false
			if !unreadable && bytes.Equal(disk.Read(e.Header, 1), damaged) {
				disklogtest.RotHeader(disk, e.Header, 24, 0x10)
			}
			restart(1)
			for k, lead := range [][]Member{{{Disk: 2}, {Disk: 1}, {Disk: 3}}, {{Disk: 1}, {Disk: 2}, {Disk: 3}}, {{Disk: 3}, {Disk: 1}, {Disk: 2}}} {
				lostDroppedInterval(c, uint32(3+k), lead...)
				if st, b := readBlock(c, ch); st != StatusOK || b[0] != 7 {
					t.Errorf("disk %d leading interval %d reads block 0 as status %v, byte %v; interval 2 read X's 7", lead[0].Disk, 3+k, st, b[:min(1, len(b))])
				}
				if b := c.readNow(pg0, ch, core.BlockSize, core.BlockSize); b[0] != 5 {
					t.Errorf("disk %d leading interval %d reads block 1 as %d; Z's 5 was acknowledged", lead[0].Disk, 3+k, b[0])
				}
			}
		})
	}
}

// A disk with no free segment gives a lost record up as any other does: it opens, the record stays lost once its header reads
// well again, and the chunk logged after it reports the same at each start.
func TestAFullDiskKeepsALostRecordLost(t *testing.T) {
	for _, full := range []bool{false, true} {
		h := newRecoveryHarness(t)
		a := core.ChunkID{Volume: 1, Inode: 7, Index: 1}
		h.sync(h.persist(0, 1, 3, nil))
		h.sync(h.numbered(a, 0, 1, MakeVersion(3, 1), 1))
		h.sync(h.numbered(a, 0, 1, MakeVersion(3, 2), 2))
		x, _ := h.s.Index().Lookup(testPool, a, 0)
		h.sync(h.numbered(a, 1, 1, MakeVersion(3, 3), 3))
		h.inv.Off(invReplay)
		h.inv.Off(invReads)
		h.inv.Off(invAcked)
		h.cfg.Log.Plants.NoRoom = full
		sound := h.disk.Read(x.Header, 1)
		disklogtest.RotHeader(h.disk, x.Header, 60, 1)
		for start := range 3 {
			restart(h)
			if h.s.Err() != nil || h.s.LostLSN() == 0 || len(h.s.GivenUp()) != 1 || h.s.GivenUp()[0].LBA != x.Header {
				t.Fatalf("full %v, start %d: opens with %v, lost LSN %d, given up %v", full, start, h.s.Err(), h.s.LostLSN(), h.s.GivenUp())
			}
			got, _ := h.peerState(0, 1)
			if len(got) != 1 || got[0].Whole != 0 || got[0].Doubt != MakeVersion(3, 3) {
				t.Errorf("full %v, start %d: reported %+v", full, start, got)
			}
			if start == 0 {
				if string(h.disk.Read(x.Header, 1)) == string(sound) {
					t.Fatal("the header is sound at once")
				}
				disklogtest.RotHeader(h.disk, x.Header, 60, 1)
			}
		}
	}
}
