package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// At commit_depth 2 a cleaner pass's copies fill the cleaner lane's segment, every older copy of which is dead
// and behind the replay floor, and open another, both rounds in flight. The segment opened leaves room short
// enough for a second pass (clean_free 5 above what was free), for which the filled one is the best victim,
// nothing live in it: the copies in flight to it stay readable.
func TestASecondPassLeavesTheSegmentTheFirstOnesCopiesAreInFlightTo(t *testing.T) {
	cfg := cleanConfig()
	cfg.Log.CommitDepth = 2
	h := primedWith(t, cfg)
	log, r := h.s.Log(), core.NewRand(11)
	chunks := []core.ChunkID{chunk(1), chunk(2)}
	put := func(i uint32) {
		data := make([]byte, core.BlockSize)
		r.Fill(data)
		h.sync(h.write(chunks[i/64], i%64*core.BlockSize, data, 0))
	}
	for range 40 {
		h.s.cfg.CleanFree = -1
		h.settle()
		var lane uint32
		var newest uint64
		for s := uint32(1); s < cleanGeo.SegmentCount; s++ {
			if u, stream := log.Usage(s); stream == disklog.Cold && u.Newest > newest {
				lane, newest = s, u.Newest
			}
		}
		for i := range uint32(128) {
			if e, ok := h.s.Index().Lookup(testPool, chunks[i/64], uint16(i%64)); ok && uint32(uint64(e.Header)/uint64(cleanGeo.SegmentBlocks)) == lane {
				put(i)
			}
		}
		for log.ReplayFloor() < newest {
			put(0)
		}
		h.clean(log.FreeOutsideReserve() + 5)
		h.holds()
	}
	for i := range uint32(128) {
		h.readNow(chunks[i/64], i%64*core.BlockSize, core.BlockSize)
	}
}
