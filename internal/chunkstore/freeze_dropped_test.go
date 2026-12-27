package chunkstore

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// otherPG is a chunk of the PG of two that c is not in.
func otherPG(c core.ChunkID) core.ChunkID {
	for i := uint32(5); ; i++ {
		if g := chunk(i); core.PGIndexOf(g.Hash(), 2) != core.PGIndexOf(c.Hash(), 2) {
			return g
		}
	}
}

// opensTwice crashes the disk with nothing in flight landing and opens it again, two times over.
func (h *harness) opensTwice() {
	h.t.Helper()
	for i := range 2 {
		h.disk.Crash(func(int, core.LBA) bool { return false })
		if opened := h.reopen(disklog.ModeOpen); !opened || h.s.Err() != nil {
			h.t.Fatalf("start %d: the disk serves %v: %v", i+1, opened, h.s.Err())
		}
	}
}

// A chunk's first write, 2.1, and 2.2, which a snapshot between them had freeze 2.1, are held back and then dropped: by a decision that keeps nothing of
// the chunk, or in memory as the disk left its group. The disk then holds nothing of the chunk and tells peering so, before a restart and after one. The chunk
// is written anew after another snapshot, which freezes the absent chunk, and the disk opens again.
func TestADiskOpensPastAFreezeOfADroppedFirstWrite(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		left, restart bool
	}{{"a decision", false, false}, {"leaving", true, false}, {"a decision, then a restart", false, true}, {"leaving, then a restart", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarnessOn(t, testConfig(), slotSeedGeometry)
			for _, i := range []string{invReplay, invAcked, invReads, invVersions} {
				h.inv.Off(i)
			}
			a := chunk(2)
			h.sync(h.persist(0, 1, 2, nil))
			h.gated(a, 0, fill(core.BlockSize, 1), 2)
			h.gatedAt(a, 0, fill(core.BlockSize, 2), 2, 2)
			h.settle()
			list := []ChunkVersion{{Chunk: a, Version: 0}}
			if tc.left {
				if err := h.s.DropLeft(&h.ctx, testPool, a, &h.out); err != nil {
					t.Fatal(err)
				}
				h.take()
				list = nil
			}
			h.sync(h.persist(0, 1, 3, list))
			h.settleChunk(a, 0)
			if tc.restart {
				restart(h)
			}
			peers, _ := h.peerState(0, 1)
			if i := slices.IndexFunc(peers, func(p ChunkPeer) bool { return p.Chunk == a }); i >= 0 && (peers[i].Logged != 0 || peers[i].Whole != 0 || peers[i].Doubt != 0) {
				t.Errorf("peering hears %+v of a chunk whose writes were all dropped", peers[i])
			}
			h.gatedAt(a, 0, fill(core.BlockSize, 3), 3, 3)
			h.settle()
			v := h.s.Newest(testPool, a)
			h.settleChunk(a, v)
			h.opensTwice()
			h.sync(h.persist(0, 1, 4, nil))
			h.settleChunk(a, v)
			if ch, _ := h.s.Index().Chunk(testPool, a); ch.Whole != v || h.block(a, 0, 0)[0] != 3 {
				t.Errorf("after two restarts the chunk is %+v and its block 0 reads %d, want %#x whole and 3", ch, h.block(a, 0, 0)[0], v)
			}
		})
	}
}

// A power cut tears a chunk's first write after a snapshot, which froze the absent chunk. An operator gives the group's interval up, which drops the chunk, and
// a refill brings it back from another member. A write of another group that is still undecided has each start read the log from before all that: the freeze
// then meets a chunk that exists.
func TestADiskOpensPastAFreezeOlderThanAGiveUpAndARefill(t *testing.T) {
	t.Parallel()
	cfg := testConfig()
	cfg.Log.MaxRecordBytes = 16 * core.BlockSize
	h := newHarnessOn(t, cfg, slotSeedGeometry)
	h.oracle = sim.NewOracle[writtenRecord](0, newStoreModel())
	for _, i := range []string{invReplay, invAcked, invReads, invVersions, invMove} {
		h.inv.Off(i)
	}
	a := chunk(2)
	pg, g, v := core.PGIndexOf(a.Hash(), 2), otherPG(a), MakeVersion(2, 5)
	h.sync(h.persist(0, 2, 2, nil))
	h.sync(h.persist(1, 2, 2, nil))
	h.gated(g, 0, fill(core.BlockSize, 7), 2)
	h.settle()
	base := h.executed
	h.crashIf = func(*core.Action) bool { return h.executed == base+4 }
	h.gatedAt(a, 0, fill(600*core.BlockSize, 1), 2, 1)
	if !crashes(h.settle) {
		t.Fatal("no power cut")
	}
	restart(h)
	if newest, whole := h.s.Newest(testPool, a), h.s.newestWhole(testPool, a); newest != MakeVersion(2, 1) || whole != 0 {
		t.Fatalf("the disk holds the first write at %#x, whole at %#x: want it torn", newest, whole)
	}
	h.sync(h.drop(a, 3))
	h.sync(h.persist(pg, 2, 4, []ChunkVersion{{Chunk: a, Version: v}}))
	id := h.recoverWrite(Request{Pool: testPool, Chunk: a, Interval: 4, HasVer: true, Ver: v, Buf: recoveryBuf(h, map[uint16]byte{0: 5})})
	h.settle()
	if err := h.reply(id).Err; err != nil {
		t.Fatal(err)
	}
	h.oracle = nil
	h.checkpointed()
	h.opensTwice()
	if ch, _ := h.s.Index().Chunk(testPool, a); ch.Whole != v || h.block(a, 0, 0)[0] != 5 {
		t.Errorf("after two restarts the chunk is %+v and its block 0 reads %d, want the refill's %#x whole and 5", ch, h.block(a, 0, 0)[0], v)
	}
}

// checkpointed takes checkpoints between writes of chunk 1 until a start reads the log from one of them.
func (h *harness) checkpointed() {
	h.t.Helper()
	was := h.s.Log().ReplayFloor()
	for range 3 {
		h.s.beginCheckpoint(&h.ctx, true, &h.out)
		h.take()
		for i := range 40 {
			h.sync(h.write(chunk(1), 0, fill(64*core.BlockSize, byte(i)), 0))
			h.settle()
		}
	}
	if h.s.Log().ReplayFloor() == was {
		h.t.Fatal("no start would read the log from a later record")
	}
}
