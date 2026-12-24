package chunkstore

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// The disk fails one of the writes a long member write or a gated one becomes. Whichever it is, every part's buffer goes back to the pool once, and
// the pool's counts of buffers and of writes' bytes are what they were.
func TestReviewALongWriteWithAFailedPartGivesEveryBufferBack(t *testing.T) {
	for _, gated := range []bool{false, true} {
		for k := range 8 {
			t.Run(fmt.Sprintf("gated %v, disk write %d fails", gated, k), func(t *testing.T) {
				h := newHarness(t, testConfig())
				h.bytes = nil
				used, live, n, failed := h.pool.Used(), h.pool.Live(), 0, false
				h.failIf = func(_ int, a *core.Action) bool {
					if a.Kind != core.ActDiskWrite {
						return false
					}
					n++
					failed = failed || n == k+1
					return n == k+1
				}
				data := make([]byte, 600*core.BlockSize)
				buf, err := h.pool.AllocFor(len(data), core.UseCopy)
				if err != nil {
					t.Fatal(err)
				}
				r := Request{Pool: testPool, ID: h.change(chunkC), Chunk: chunkC, Len: uint32(len(data)), Buf: buf, Version: MakeVersion(1, 1)}
				if gated {
					r.Version, r.Interval, r.Gated = 0, 1, true
				}
				h.s.Write(&h.ctx, r, &h.out)
				h.take()
				for h.step() {
				}
				if gated {
					h.s.Settle(&h.ctx, testPool, chunkC, 0, &h.out)
					h.take()
					for h.step() {
					}
				}
				if !failed {
					t.Skip("the write took fewer disk writes")
				}
				t.Logf("used %d live %d, before %d %d; reply %+v", h.pool.Used(), h.pool.Live(), used, live, h.replies[r.ID])
				if h.pool.Used() > used || h.pool.Live() > live {
					t.Errorf("the pool holds %d bytes in %d buffers, before %d in %d", h.pool.Used(), h.pool.Live(), used, live)
				}
			})
		}
	}
}

// Readers never stop: each sends its next read once its last is answered. What do writers of 4 MiB get in 10 s?
func TestReviewWritersBesideReadersThatNeverStop(t *testing.T) {
	for _, tc := range []struct{ readers, blocks int }{{64, 32}, {256, 32}, {400, 32}, {32, 256}, {13, 1024}} {
		t.Run(fmt.Sprintf("%d readers of %d KiB a disk", tc.readers, tc.blocks*4), func(t *testing.T) {
			s := newRoomLoad(t, [3]uint32{1, 2, 3}, [3]uint32{2, 3, 4}, [3]uint32{3, 4, 1}, [3]uint32{4, 1, 2})
			for pg := range uint32(4) {
				s.add(pg, core.BlocksPerChunk, 13)
			}
			ids, reads, readRefused := make([]core.RequestID, 4*tc.readers), 0, 0
			start, seconds := s.s.Time(), 0
			last := 0
			for s.s.Time() < start+3*sec && len(s.asks) == 0 {
				s.run(4_000)
				for i := range ids {
					rp, answered := s.cl.replies[ids[i]]
					if ids[i] != 0 && !answered {
						continue
					}
					if answered {
						reads++
						if rp.Status != StatusOK {
							readRefused++
						}
						delete(s.cl.replies, ids[i])
						delete(s.cl.data, ids[i])
					}
					pg := core.PGID{Pool: testPool, Index: uint32(i % 4)}
					s.nextID++
					ids[i] = s.nextID
					ev := core.Event{Kind: core.EvNetRecv, Peer: s.client}
					rd := Read{ID: ids[i], PG: s.pgFields(pg), Chunk: chunkIn(pg, 4, 0), Len: uint32(tc.blocks) * core.BlockSize}
					ev.Msg.Len = uint16(copy(ev.Msg.Body[:], AppendRead(nil, &rd)))
					s.call(s.primary(pg), func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.OnEvent(ctx, &ev, out) })
				}
				if at := int((s.s.Time() - start) / sec); at > seconds {
					done, worst := s.total(0, 4)
					var used []int
					for d := range uint32(4) {
						used = append(used, s.s.Node(d).Pool().Available()>>20)
					}
					t.Logf("%d s: %d writes this second, slowest so far %d ms, %d write refusals; %d reads, %d refused; MiB free %v", at, done-last, worst/1000, s.refused, reads, readRefused, used)
					seconds, last = at, done
				}
			}
			none := 0
			for _, q := range s.reqs {
				if q.done == 0 {
					none++
				}
			}
			t.Logf("%d of %d writers never answered; %d intervals asked", none, len(s.reqs), len(s.asks))
		})
	}
}

// Two disks, each a member of the PG the other leads, both under 4 MiB writes, and slow readers whose answers hold part of each pool for good.
func TestReviewTwoDisksThatOweEachOtherCopies(t *testing.T) {
	for _, held := range []int{14, 16, 22, 30} {
		t.Run(fmt.Sprintf("%d MiB of answers held", held), func(t *testing.T) {
			s := newRoomLoad(t, [3]uint32{1, 2, 3}, [3]uint32{2, 1, 4})
			var bufs [2][]core.IOBuf
			for d := range uint32(2) {
				for range held * 8 {
					b, err := s.s.Node(d).Pool().Alloc(128 << 10)
					if err != nil {
						t.Fatal(err)
					}
					bufs[d] = append(bufs[d], b)
				}
			}
			for pg := range uint32(2) {
				s.add(pg, core.BlocksPerChunk, 13)
			}
			last := 0
			show := func(when string) {
				done, worst := s.total(0, 2)
				t.Logf("%s: %d writes more, slowest %d ms, %d refused, %d asks; MiB free %d %d", when, done-last, worst/1000, s.refused, len(s.asks),
					s.s.Node(0).Pool().Available()>>20, s.s.Node(1).Pool().Available()>>20)
				last = done
			}
			for i := range 4 {
				s.run(sec / 2)
				show(fmt.Sprintf("held, %d ms", (i+1)*500))
			}
			for d := range uint32(2) {
				for _, b := range bufs[d] {
					s.s.Node(d).Pool().Free(b)
				}
			}
			s.run(sec / 2)
			show("answers sent, 500 ms on")
		})
	}
}
