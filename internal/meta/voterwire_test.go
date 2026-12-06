package meta

import (
	"bytes"
	"encoding/binary"
	"testing"

	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

func FuzzDecodeVoterAsk(f *testing.F) {
	fuzzNodeWire(f, func(pool core.BufPool, m *core.Msg) {
		_ = encodeVoterAsk(pool, 1, 77, 3, m)
	}, func(pool core.BufPool, m *core.Msg) (core.Msg, bool) {
		var again core.Msg
		g, _, _, _ := Peek(m)
		log, round, err := decodeVoterAsk(pool, m)
		if err != nil {
			return again, false
		}
		if err := encodeVoterAsk(pool, g, log, round, &again); err != nil {
			panic(err)
		}
		return again, true
	})
}

func FuzzDecodeVoterAnswer(f *testing.F) {
	fuzzNodeWire(f, func(pool core.BufPool, m *core.Msg) {
		_ = encodeVoterAnswer(pool, 1, &voterAnswer{logged: true, heard: []uint32{2, 3}, index: 9, members: []uint32{1, 2, 3}, round: 4,
			voterSets: voterSets{fenced: []uint32{3}, deleted: []uint32{4, 5}}}, m)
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

// FuzzRecordsLoad: a records entry loads only as peers sorted by node, which encode back to it.
func FuzzRecordsLoad(f *testing.F) {
	f.Add([]byte{1, 0, 0, 0, 9, 0, 0, 0, 0, 0, 0, 0, 1, 2, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0})
	f.Fuzz(func(t *testing.T, b []byte) {
		r := records{st: raftshard.NewStorage()}
		r.st.Append([]raftpb.Entry{{Index: 1, Term: 1, Data: b}})
		if r.load() != nil {
			return
		}
		var again []byte
		for i, p := range r.peers {
			if i > 0 && r.peers[i-1].node >= p.node {
				t.Fatalf("peers out of order: %+v", r.peers)
			}
			again = le.AppendUint64(le.AppendUint32(again, p.node), p.log)
			if p.heard {
				again = append(again, 1)
			} else {
				again = append(again, 0)
			}
		}
		if !bytes.Equal(again, b) {
			t.Fatalf("%x loaded as %+v", b, r.peers)
		}
	})
}

func FuzzDecodeHolds(f *testing.F) {
	encode := func(pool core.BufPool, g, round uint64, m *core.Msg) error {
		return encodeBody(pool, g, KindHolds, 0, binary.AppendUvarint(nil, round), m)
	}
	fuzzNodeWire(f, func(pool core.BufPool, m *core.Msg) {
		_ = encode(pool, 1, 3, m)
	}, func(pool core.BufPool, m *core.Msg) (core.Msg, bool) {
		var again core.Msg
		g, _, _, _ := Peek(m)
		round, err := decodeHolds(pool, m)
		if err != nil {
			return again, false
		}
		if err := encode(pool, g, round, &again); err != nil {
			panic(err)
		}
		return again, true
	})
}
