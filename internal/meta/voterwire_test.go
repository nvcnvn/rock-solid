package meta

import (
	"bytes"
	"testing"

	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

func FuzzDecodeVoterAsk(f *testing.F) {
	fuzzNodeWire(f, nodeWire["VoterAsk"].seed, nodeWire["VoterAsk"].recode)
}

func FuzzDecodeVoterAnswer(f *testing.F) {
	fuzzNodeWire(f, nodeWire["VoterAnswer"].seed, nodeWire["VoterAnswer"].recode)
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
			var flags byte
			if p.heard {
				flags |= recordHeard
			}
			if p.deleted {
				flags |= recordDeleted
			}
			again = append(again, flags)
		}
		if !bytes.Equal(again, b) {
			t.Fatalf("%x loaded as %+v", b, r.peers)
		}
	})
}

func FuzzDecodeHolds(f *testing.F) {
	fuzzNodeWire(f, nodeWire["Holds"].seed, nodeWire["Holds"].recode)
}
