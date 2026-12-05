package meta

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

func FuzzDecodeVoterAsk(f *testing.F) {
	fuzzNodeWire(f, func(pool core.BufPool, m *core.Msg) {
		_ = encodeVoterAsk(pool, 1, 77, m)
	}, func(pool core.BufPool, m *core.Msg) (core.Msg, bool) {
		var again core.Msg
		g, _, _, _ := Peek(m)
		log, err := decodeVoterAsk(pool, m)
		if err != nil {
			return again, false
		}
		if err := encodeVoterAsk(pool, g, log, &again); err != nil {
			panic(err)
		}
		return again, true
	})
}

func FuzzDecodeVoterAnswer(f *testing.F) {
	fuzzNodeWire(f, func(pool core.BufPool, m *core.Msg) {
		_ = encodeVoterAnswer(pool, 1, &voterAnswer{logged: true, heard: []uint32{2, 3}, index: 9, members: []uint32{1, 2, 3}}, m)
	}, func(pool core.BufPool, m *core.Msg) (core.Msg, bool) {
		var again core.Msg
		var a voterAnswer
		g, _, _, _ := Peek(m)
		if decodeVoterAnswer(pool, m, &a) != nil {
			return again, false
		}
		if err := encodeVoterAnswer(pool, g, &a, &again); err != nil {
			panic(err)
		}
		return again, true
	})
}
