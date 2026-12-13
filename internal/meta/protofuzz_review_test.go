package meta

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A malformed Txn or Read the fuzzer sent that a replica answers as served breaks "an illegal
// client message never changes committed state or another client's view": a decoder that took it
// answers it, as a replica whose DecodeRead takes trailing bytes does, which no other check sees.
func TestTheMetadataFuzzerFailsAnAnswerServingAMalformedMessage(t *testing.T) {
	pool := sim.NewPool(1<<20, 0)
	ctx := &core.Context{Pool: pool}
	for _, read := range []bool{true, false} {
		f := &metaFuzzer{puts: map[uint64]uint64{}, reads: map[uint64]uint64{}, bad: map[uint64]bool{7: true}}
		ev := core.Event{Kind: core.EvNetRecv}
		var err error
		if read {
			err = EncodeReadAnswer(pool, dataGroup, &ReadAnswer{Token: 7, KVs: []KV{{Key: fuzzKey(), Value: make([]byte, 8)}}}, &ev.Msg)
		} else {
			err = EncodeAnswer(pool, dataGroup, &Answer{Token: 7}, &ev.Msg)
		}
		if err != nil {
			t.Fatal(err)
		}
		f.answer(ctx, &ev)
		if f.illegal == nil {
			t.Errorf("read %v: a malformed message's token answered as served passes the fuzzer's checks", read)
		}
	}
}
