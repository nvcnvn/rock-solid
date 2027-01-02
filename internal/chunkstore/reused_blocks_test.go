package chunkstore

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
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

func restartServing(h *harness) {
	restart(h)
	h.s.SetSessions(SessionTable{Next: 1})
}
