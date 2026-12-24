package chunkstore

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// Every disk is well. Clients write 4 MiB blocks to each and read beside them, a reader sending its next read once its last is answered. No PG's
// interval ends, as it does when a member fails a copy: one longer than a log record is cut up into buffers of their own, which the pool may lack
// once the copy is taken in.
func TestReadsBesideLongWritesEndNoInterval(t *testing.T) {
	for _, tc := range []struct{ readers, blocks int }{{16, 32}, {64, 32}, {8, 256}, {4, core.BlocksPerChunk}} {
		t.Run(fmt.Sprintf("%d readers of %d KiB a disk", tc.readers, tc.blocks*4), func(t *testing.T) {
			s := newRoomLoad(t, [3]uint32{1, 2, 3}, [3]uint32{2, 3, 4}, [3]uint32{3, 4, 1}, [3]uint32{4, 1, 2})
			for pg := range uint32(4) {
				s.add(pg, core.BlocksPerChunk, 13)
			}
			ids := make([]core.RequestID, 4*tc.readers)
			start := s.s.Time()
			for end := start + 700_000; s.s.Time() < end && len(s.asks) == 0; s.run(4_000) {
				for i := range ids {
					if _, answered := s.cl.replies[ids[i]]; ids[i] != 0 && !answered {
						continue
					}
					pg := core.PGID{Pool: testPool, Index: uint32(i % 4)}
					s.nextID++
					ids[i] = s.nextID
					ev := core.Event{Kind: core.EvNetRecv, Peer: s.client}
					rd := Read{ID: ids[i], PG: s.pgFields(pg), Chunk: chunkIn(pg, 4, 0), Len: uint32(tc.blocks) * core.BlockSize}
					ev.Msg.Len = uint16(copy(ev.Msg.Body[:], AppendRead(nil, &rd)))
					s.call(s.primary(pg), func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.OnEvent(ctx, &ev, out) })
				}
			}
			if len(s.asks) > 0 {
				t.Errorf("PG %d's interval ended %d ms into the run", s.asks[0].PG.Index, (s.s.Time()-start)/1000)
			}
		})
	}
}
