package chunkstore

import (
	"math"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A refill's records lie in the log in one piece as the store hands them over: its end is last, and a decision or a write of its PG or another
// that comes while they are still on their way lies behind that end. Replay relies on it: it keeps what it read of a refill past no end
// but the log's, and takes a part found after its end for no part of it. The refill here is larger than two segments.
func TestNoDecisionLiesAmongTheRecordsOfARefill(t *testing.T) {
	for _, depth := range []int{1, 4} {
		cfg := testConfig()
		cfg.Log.MaxRecordBytes, cfg.Log.CommitDepth = 16*core.BlockSize, depth
		h := newHarnessWithPool(t, cfg, disklog.Geometry{SegmentBlocks: 64, SegmentCount: 96}, sim.NewPool(64<<20, 0), sim.DefaultDiskSettings())
		h.oracle, h.bytes = sim.NewOracle[writtenRecord](0, newStoreModel()), nil
		h.inv.Off(invVersions)
		h.s.SetSessions(SessionTable{Next: 1})
		pg := core.PGIndexOf(chunkC.Hash(), 2)
		other := chunk(1)
		for i := uint32(2); core.PGIndexOf(other.Hash(), 2) == pg; i++ {
			other = chunk(i)
		}
		const blocks = 200
		h.sync(h.memberWrite(chunkC, 0, blocks, MakeVersion(3, 1), 1))
		h.sync(h.persist(pg, 2, 4, []ChunkVersion{{Chunk: chunkC, Version: MakeVersion(3, 2)}}))

		logged := map[uint64][]disklog.Entry{}
		h.crashIf = func(a *core.Action) bool {
			if a.Kind != core.ActDiskWrite {
				return false
			}
			var img []byte
			for _, v := range a.Vec {
				img = append(img, h.pool.Bytes(v.Buf)[:v.Len]...)
			}
			lba := a.LBA
			seq := h.seqOf[uint32(uint64(lba)/uint64(h.s.sb.SegmentBlocks))]
			if sh, err := disklog.DecodeSegmentHeader(img); err == nil {
				seq, img, lba = sh.Seq, img[core.BlockSize:], lba+1
			}
			if d, err := disklog.DecodeRecord(img, disklog.Place{LogID: h.s.sb.LogID, Seq: seq, Offset: uint32(uint64(lba) % uint64(h.s.sb.SegmentBlocks))}, math.MaxUint32, nil); err == nil {
				logged[d.Record.LSN] = slices.Clone(d.Entries)
			}
			return false
		}
		img := map[uint16]byte{}
		for b := range uint16(blocks) {
			img[b] = 2
		}
		ids := []uint64{
			h.memberWrite(other, 0, 20, MakeVersion(1, 1), 3),
			h.recoverWrite(Request{Pool: testPool, Chunk: chunkC, HasVer: true, Ver: MakeVersion(3, 2), Interval: 4, Buf: recoveryBuf(h, img)}),
			h.persist(pg, 2, 5, nil),
			h.persist(1-pg, 2, 5, nil),
			h.memberWrite(other, 0, 20, MakeVersion(5, 1), 4),
			h.memberWrite(chunkC, 0, 20, MakeVersion(5, 1), 5),
		}
		h.settle()
		h.crashIf = nil
		for _, id := range ids {
			h.ok(id)
		}

		lsns, parts, ended, behind := make([]uint64, 0, len(logged)), 0, false, 0
		for lsn := range logged {
			lsns = append(lsns, lsn)
		}
		slices.Sort(lsns)
		for _, lsn := range lsns {
			for _, e := range logged[lsn] {
				switch {
				case e.Kind == disklog.EntryRecovered:
					ended = true
				case heldKind(e.Kind) && e.Chunk == chunkC && e.Version == MakeVersion(3, 2):
					if parts++; ended {
						t.Errorf("depth %d: a part of the refill at LSN %d, past its end", depth, lsn)
					}
				case parts > 0 && !ended:
					t.Errorf("depth %d: %+v at LSN %d, among the refill's records", depth, e, lsn)
				case e.Kind == disklog.EntryDecision && ended:
					behind++
				}
			}
		}
		if parts < 10 || !ended || behind != 2 {
			t.Errorf("depth %d: %d parts, ended %v, %d decisions behind: not the log this test is about", depth, parts, ended, behind)
		}
	}
}
