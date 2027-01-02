package chunkstore

import (
	"bytes"
	"fmt"
	"math"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// reuseRun is a store that holds 8 blocks of 1s of chunkC at version 3.1, whose log segment seg holds nothing else the store needs,
// with a replay point past that write.
type reuseRun struct {
	*harness
	seg uint32
}

func newReuseRun(t *testing.T, plant plants) *reuseRun {
	t.Helper()
	cfg := cleanConfig()
	cfg.Log.MaxRecordBytes = 16 * core.BlockSize
	cfg.Log.MaxReplayBytes = 4096 * core.BlockSize
	r := &reuseRun{harness: newHarness(t, cfg)}
	r.oracle = sim.NewOracle[writtenRecord](0, newStoreModel())
	r.plant, r.s.plant = plant, plant
	for _, i := range []string{invReads, invReplay, invAcked, invVersions, invMove} {
		r.inv.Off(i)
	}
	r.bytes = nil
	r.s.SetSessions(SessionTable{Next: 1})
	r.sync(r.memberWrite(chunkC, 0, 8, MakeVersion(3, 1), 1))
	e, _ := r.s.Index().Lookup(testPool, chunkC, 0)
	r.seg = uint32(uint64(e.Header) / uint64(r.s.sb.SegmentBlocks))
	for i := range uint32(40) {
		r.sync(r.memberWrite(chunk(1), 0, 64, MakeVersion(3, 1+i), 0x40))
	}
	for i := range uint32(3) {
		r.s.beginCheckpoint(&r.ctx, true, &r.out)
		r.take()
		r.settle()
		r.sync(r.memberWrite(chunk(1), 0, 64, MakeVersion(3, 100+2*i), 0x41))
		r.sync(r.memberWrite(chunk(1), 0, 64, MakeVersion(3, 101+2*i), 0x41))
	}
	return r
}

// reuse cleans the disk and writes other chunks' blocks, all 0x77, until they lie in seg, or the floor keeps it from them.
func (r *reuseRun) reuse() {
	r.clean(int(r.s.sb.SegmentCount))
	for i := uint32(0); i < 300; i++ {
		if u, _ := r.s.Log().Usage(r.seg); u.Live >= 16 {
			return
		}
		r.sync(r.memberWrite(chunk(7+i%3), 0, 8, MakeVersion(5, 1+i), 0x77))
	}
}

// endOfRefill runs f and gives the header of the record it logs a refill's end in, 0 for none.
func endOfRefill(r *harness, f func()) core.LBA {
	_, end := recordsOfRefill(r, f)
	return end
}

// recordsOfRefill runs f and gives the headers of the records it logs chunkC's writes in, and of the one it logs a refill's end in.
func recordsOfRefill(r *harness, f func()) (parts []core.LBA, end core.LBA) {
	r.crashIf = func(a *core.Action) bool {
		if a.Kind != core.ActDiskWrite {
			return false
		}
		var img []byte
		for _, v := range a.Vec {
			img = append(img, r.pool.Bytes(v.Buf)[:v.Len]...)
		}
		lba := a.LBA
		seq := r.seqOf[uint32(uint64(lba)/uint64(r.s.sb.SegmentBlocks))]
		if sh, err := disklog.DecodeSegmentHeader(img); err == nil {
			seq, img, lba = sh.Seq, img[core.BlockSize:], lba+1
		}
		at := disklog.Place{LogID: r.s.sb.LogID, Seq: seq, Offset: uint32(uint64(lba) % uint64(r.s.sb.SegmentBlocks))}
		if d, err := disklog.DecodeRecord(img, at, math.MaxUint32, nil); err == nil {
			for _, e := range d.Entries {
				if e.Kind == disklog.EntryRecovered {
					end = lba
				} else if heldKind(e.Kind) && e.Chunk == chunkC {
					parts = append(parts, lba)
				}
			}
		}
		return false
	}
	f()
	r.crashIf = nil
	return parts, end
}

func (r *reuseRun) giveUp(interval uint32) {
	id := r.id()
	r.s.Revert(&r.ctx, id, testPool, chunkC, interval, &r.out)
	r.take()
	r.sync(id)
}

// foreign reports a block of chunkC that reads, with no error, as the other chunks' 0x77.
func (r *reuseRun) foreign() error {
	for b := range uint32(8) {
		id := r.read(chunkC, b*core.BlockSize, core.BlockSize)
		r.settle()
		rp := r.reply(id)
		if rp.Err != nil {
			continue
		}
		got := r.pool.Bytes(rp.Buf)[0]
		r.pool.Free(rp.Buf)
		if got == 0x77 {
			ch, _ := r.s.Index().Chunk(testPool, chunkC)
			return fmt.Errorf("block %d of the chunk reads another chunk's bytes with no error; the index holds %+v", b, ch)
		}
	}
	return nil
}

// A refill of 3.2 ends, the blocks of 3.1 it replaced go to other chunks, and the record with the refill's end is lost to a bad sector.
// The chunk is then given up. It may read as 3.1, as zeros or fail, never as another chunk.
func TestAGiveUpPastARefillWhoseEndIsLostReadsNoOtherChunk(t *testing.T) {
	t.Parallel()
	for _, restarted := range []bool{false, true} {
		t.Run(fmt.Sprintf("restarted before the reuse %v", restarted), func(t *testing.T) {
			r, want := newReuseRun(t, plants{}), MakeVersion(3, 2)
			r.sync(r.persist(0, 1, 4, []ChunkVersion{{Chunk: chunkC, Version: want}}))
			end := endOfRefill(r.harness, func() { r.sync(r.recoverWrite(refillOf(r.harness, want))) })
			if restarted {
				restartServing(r.harness)
			}
			r.reuse()
			loseHeader(r.disk, end, sim.DamageRead)
			restartServing(r.harness)
			r.giveUp(4)
			if err := r.foreign(); err != nil {
				t.Error(err)
			}
		})
	}
}

// The same of a chunk that lies whole in a chunk slot at 3.1, which the refill empties: the slot waits, over a restart too, so the chunk reads as 3.1.
func TestAChunkSlotARefillEmptiedWaitsForTheReplayFloor(t *testing.T) {
	t.Parallel()
	for _, restarted := range []bool{false, true} {
		t.Run(fmt.Sprintf("restarted before the reuse %v", restarted), func(t *testing.T) {
			h := newHarnessOn(t, testConfig(), slotGeometry)
			for _, i := range []string{invReads, invReplay, invAcked, invVersions, invMove} {
				h.inv.Off(i)
			}
			h.oracle, h.bytes = sim.NewOracle[writtenRecord](0, newStoreModel()), nil
			h.s.SetSessions(SessionTable{Next: 1})
			h.sync(h.memberWrite(chunkC, 0, core.BlocksPerChunk, MakeVersion(3, 1), 1))
			e, _ := h.s.ix.Lookup(testPool, chunkC, 0)
			slot, in := h.s.ix.slotOf(e)
			if !in {
				t.Fatalf("the chunk took no slot: %+v", e)
			}
			want := MakeVersion(3, 2)
			h.sync(h.persist(0, 1, 4, []ChunkVersion{{Chunk: chunkC, Version: want}}))
			data := map[uint16]byte{}
			for b := range uint16(core.BlocksPerChunk) {
				data[b] = 2
			}
			r := &reuseRun{harness: h}
			end := endOfRefill(h, func() {
				h.sync(h.recoverWrite(Request{Pool: testPool, Chunk: chunkC, HasVer: true, Ver: want, Interval: 4, Buf: recoveryBuf(h, data)}))
			})
			if h.s.ix.Live(slot) != 0 {
				t.Fatal("the refill left the slot in use")
			}
			if restarted {
				restartServing(h)
			}
			for i := range uint32(6) {
				h.sync(h.memberWrite(chunk(7+i), 0, core.BlocksPerChunk, MakeVersion(5, 1), 0x77))
			}
			loseHeader(h.disk, end, sim.DamageRead)
			restartServing(h)
			r.giveUp(4)
			for _, b := range []uint32{0, 500, core.BlocksPerChunk - 1} {
				if got := h.readNow(chunkC, b*core.BlockSize, core.BlockSize); !bytes.Equal(got, fill(core.BlockSize, 1)) {
					t.Errorf("block %d reads %#x, want 3.1's 1", b, got[0])
				}
			}
		})
	}
}

// 4.1 overwrites 3.1 and is decided, the disk restarts, the blocks of 3.1 go to other chunks, and the record of
// 4.1 is lost to a bad sector. The chunk may read as 3.1 or fail, never as another chunk.
func TestAnOverwriteWhoseRecordIsLostReadsNoOtherChunk(t *testing.T) {
	t.Parallel()
	r := newReuseRun(t, plants{})
	r.sync(r.persist(0, 1, 4, nil))
	r.sync(r.memberWrite(chunkC, 0, 8, MakeVersion(4, 1), 2))
	e, _ := r.s.Index().Lookup(testPool, chunkC, 0)
	r.sync(r.persist(0, 1, 5, nil))
	restartServing(r.harness)
	r.reuse()
	loseHeader(r.disk, e.Header, sim.DamageRead)
	restartServing(r.harness)
	if r.s.LostLSN() == 0 {
		t.Fatal("the disk found no record lost")
	}
	if err := r.foreign(); err != nil {
		t.Error(err)
	}
}

// A refill of 3.2 is torn; the next one of the chunk carries 4.1, a write of the interval the disk took. A later decision names nothing of the
// chunk. The torn part must not take 4.1 with it.
func TestARefillAtALaterVersionPastATornOneIsKept(t *testing.T) {
	t.Parallel()
	for steps := 0; ; steps++ {
		h, done := tornRefill(t, MakeVersion(3, 1), MakeVersion(3, 2), steps, plants{})
		if done {
			return
		}
		v := MakeVersion(4, 1)
		h.sync(h.memberWrite(chunkC, 0, 1, v, 2))
		h.sync(h.recoverWrite(refillOf(h, v)))
		h.sync(h.persist(0, 1, 5, nil))
		restartServing(h)
		if err := holdsWhole(h, v, 2); err != nil {
			t.Errorf("cut off after %d steps: %v", steps, err)
		}
	}
}

func restartServing(h *harness) {
	restart(h)
	h.s.SetSessions(SessionTable{Next: 1})
}
