package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// The replies that must not drop 41.8, or must drop it to the newest version proved, whatever else the group says.
func TestWhatEndsAVersionNeverServed(t *testing.T) {
	t.Parallel()
	ch := core.ChunkID{Volume: 1, Inode: 2}
	says := func(whole uint64) []ChunkPeer { return []ChunkPeer{{Chunk: ch, Whole: whole, Logged: whole}} }
	lists := func(doubt uint64) []ChunkPeer {
		return []ChunkPeer{{Chunk: ch, Whole: v41(7), Logged: v41(7), Listed: true, Kept: v41(8), Doubt: doubt}}
	}
	marked, plain := lists(v41(8)), lists(0)
	for _, tc := range []struct {
		name    string
		replies []peerReply
		kept    uint64
	}{
		{"the mark is of an older decision than the newest, which served it", []peerReply{{disk: 1, decided: 41, chunks: marked}, {disk: 2, decided: 42, chunks: plain}, {disk: 3, decided: 41, chunks: says(v41(7))}}, v41(8)},
		{"the mark is a lost disk's", []peerReply{{disk: 1, decided: 42, lost: true, chunks: marked}, {disk: 2, decided: 42, chunks: plain}, {disk: 3, decided: 41, chunks: says(v41(7))}}, v41(8)},
		{"another disk that lists it proves nothing", []peerReply{{disk: 1, decided: 42, chunks: marked}, {disk: 2, decided: 42, chunks: plain}}, v41(8)},
		{"a disk with nothing of the chunk proves it", []peerReply{{disk: 1, decided: 42, chunks: marked}, {disk: 3, decided: 41}}, 0},
		{"of two that prove it, the newest version counts", []peerReply{{disk: 1, decided: 42, chunks: marked}, {disk: 2, decided: 41, chunks: says(v41(7))}, {disk: 3, decided: 41, chunks: says(v41(6))}}, v41(7)},
		{"an up disk that reached the decision holds it", []peerReply{{disk: 1, decided: 42, chunks: marked}, {disk: 2, decided: 42, chunks: says(v41(8))}, {disk: 3, decided: 41, chunks: says(v41(7))}}, v41(8)},
		{"a disk outside the interval holds a later version that rests on it", []peerReply{{disk: 1, decided: 42, chunks: marked}, {disk: 5, decided: 41, chunks: says(v41(9))}}, v41(8)},
		{"an up disk that lists it holds it whole, and can't serve it", []peerReply{{disk: 1, decided: 42, chunks: marked}, {disk: 2, decided: 42, chunks: []ChunkPeer{{Chunk: ch, Whole: v41(8), Logged: v41(8), Listed: true, Kept: v41(8)}}}, {disk: 3, decided: 41, chunks: says(v41(7))}}, v41(7)},
		{"an up disk that answers lost holds it", []peerReply{{disk: 1, decided: 42, chunks: marked}, {disk: 2, decided: 42, lost: true, chunks: says(v41(8))}, {disk: 3, decided: 41, chunks: says(v41(7))}}, v41(7)},
		{"an up disk holds a later version, not kept, that rests on it", []peerReply{{disk: 1, decided: 42, chunks: marked}, {disk: 2, decided: 42, chunks: says(MakeVersion(42, 1))}, {disk: 3, decided: 41, chunks: says(v41(7))}}, v41(8)},
	} {
		if _, got := keep(keepEntry(nil), tc.replies, nil, nil, replicaPlants{}); len(got) != 1 || got[0].kept != tc.kept {
			t.Errorf("%s: decided %+v, want %#x", tc.name, got, tc.kept)
		}
	}
}

// Decision 43 keeps 41.8, in doubt on disk 1, for disk 2, which is down. No interval since 41 is known to have activated, so it says that nobody
// read it. An operator who gave up interval 42 may have given up the one that served it: then it does not say so.
func TestAVersionOfAGivenUpIntervalMayHaveBeenServed(t *testing.T) {
	t.Parallel()
	ch := core.ChunkID{Volume: 1, Inode: 2}
	for _, tc := range []struct{ given, planted bool }{{}, {given: true}, {given: true, planted: true}} {
		given := tc.given
		e := keepEntry(map[uint32][]uint32{43: {2, 3}})
		if given {
			e.Activated, e.GiveUps = 42, []GiveUp{{Interval: 42}}
		}
		_, got := keep(e, []peerReply{{disk: 1, decided: 41, chunks: []ChunkPeer{{Chunk: ch, Whole: v41(7), Logged: v41(7), Doubt: v41(8)}}}}, nil, nil, replicaPlants{unservedPlants: unservedPlants{givenUpSaysNever: tc.planted}})
		if len(got) != 1 || got[0].kept != v41(8) || !got[0].unfound || got[0].unserved != (!given || tc.planted) {
			t.Errorf("%+v: decided %+v, want 41.8 unfound, and never served unless given up, or planted", tc, got)
		}
	}
}
