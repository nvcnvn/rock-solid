package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A stood still through a metadata restore and answers with 41.8 whole, which may be a punch the restore ended or an acknowledged write. B's word
// that it never logged 41.8 proves that nobody was answered, whatever B lists or lacks besides. That B logged it over a chunk it lists or holds in part
// proves nothing, and a write B's log took part in stays, as after any other peering.
func TestTheKeepRuleOverAVersionInDoubtAfterARestore(t *testing.T) {
	t.Parallel()
	ch := core.ChunkID{Volume: 1, Inode: 2}
	v40 := func(n uint32) uint64 { return MakeVersion(40, n) }
	for _, tc := range []struct {
		name        string
		b           ChunkPeer
		kept, plain uint64
	}{
		{"B never logged it", ChunkPeer{Whole: v41(7), Logged: v41(7)}, v41(7), v41(7)},
		{"B never logged it, its chunk listed", ChunkPeer{Whole: v40(6), Logged: v40(6), Listed: true, Kept: v40(7)}, v40(7), v41(8)},
		{"B never logged it, and holds part of the one before", ChunkPeer{Whole: v41(6), Logged: v41(7)}, v41(6), v41(8)},
		{"B logged it over a chunk it lists", ChunkPeer{Whole: v40(6), Logged: v41(8), Listed: true, Kept: v40(7)}, v41(8), v41(8)},
		{"B logged it, and holds it in part", ChunkPeer{Whole: v41(7), Logged: v41(8)}, v41(8), v41(8)},
		{"B holds it", ChunkPeer{Whole: v41(8), Logged: v41(8)}, v41(8), v41(8)},
	} {
		tc.b.Chunk = ch
		for _, s := range []stood{0, stoodDoubt} {
			want := tc.kept
			if s == 0 {
				want = tc.plain
			}
			replies := []peerReply{{disk: 1, decided: 41, stood: s, chunks: []ChunkPeer{{Chunk: ch, Whole: v41(8), Logged: v41(8)}}}, {disk: 2, decided: 41, chunks: []ChunkPeer{tc.b}}}
			e := &PGEntry{Interval: 42, Activated: 41, Members: []Member{{Disk: 1}, {Disk: 2}}, Past: []PastInterval{{Interval: 41, MinLive: 1, Members: []Member{{Disk: 1}, {Disk: 2}}}}}
			if _, got := keep(e, replies, nil, nil, replicaPlants{}); len(got) != 1 || got[0].kept != want {
				t.Errorf("%s, stood %d: decided %+v, want %#x", tc.name, s, got, want)
			}
		}
	}
}
