package node

import (
	"crypto/sha256"
	"encoding/binary"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// TestReviewSwarmHistoryHash prints a hash of every call of a seed's run with its times and answers, for two runs of
// one seed to be compared.
func TestReviewSwarmHistoryHash(t *testing.T) {
	seeds.Run(t, 0, 1, func(seed uint64) {
		w := newSwarmRun(t, seed, drawSwarm(seed), nil)
		err := w.run()
		h := sha256.New()
		if e := binary.Write(h, binary.LittleEndian, w.hist.Ops()); e != nil {
			t.Fatal(e)
		}
		t.Logf("HASH seed %d: %x ops %d steps %d end %d err %v %+v", seed, h.Sum(nil)[:12], len(w.hist.Ops()), w.s.Steps(), w.s.Time(), err, w.swarmCounts)
	})
}
