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
		down    []uint32 // in interval 42: a disk that was up in it and names 41 proves that it never activated
	}{
		{"the mark is of an older decision than the newest, which served it", []peerReply{{disk: 1, decided: 41, chunks: marked}, {disk: 2, decided: 42, chunks: plain}, {disk: 3, decided: 41, chunks: says(v41(7))}}, v41(8), []uint32{1, 3}},
		{"the mark is a lost disk's", []peerReply{{disk: 1, decided: 42, lost: true, chunks: marked}, {disk: 2, decided: 42, chunks: plain}, {disk: 3, decided: 41, chunks: says(v41(7))}}, v41(8), []uint32{1, 3}},
		{"another disk that lists it proves nothing", []peerReply{{disk: 1, decided: 42, chunks: marked}, {disk: 2, decided: 42, chunks: plain}}, v41(8), nil},
		{"a disk with nothing of the chunk proves it", []peerReply{{disk: 1, decided: 42, chunks: marked}, {disk: 3, decided: 41}}, 0, nil},
		{"of two that prove it, the newest version counts", []peerReply{{disk: 1, decided: 42, chunks: marked}, {disk: 2, decided: 41, chunks: says(v41(7))}, {disk: 3, decided: 41, chunks: says(v41(6))}}, v41(7), nil},
		{"an up disk that reached the decision holds it", []peerReply{{disk: 1, decided: 42, chunks: marked}, {disk: 2, decided: 42, chunks: says(v41(8))}, {disk: 3, decided: 41, chunks: says(v41(7))}}, v41(8), nil},
		{"a disk outside the interval holds a later version that rests on it", []peerReply{{disk: 1, decided: 42, chunks: marked}, {disk: 5, decided: 41, chunks: says(v41(9))}}, v41(8), nil},
		{"an up disk that lists it holds it whole, and can't serve it", []peerReply{{disk: 1, decided: 42, chunks: marked}, {disk: 2, decided: 42, chunks: []ChunkPeer{{Chunk: ch, Whole: v41(8), Logged: v41(8), Listed: true, Kept: v41(8)}}}, {disk: 3, decided: 41, chunks: says(v41(7))}}, v41(7), nil},
		{"an up disk that answers lost holds it", []peerReply{{disk: 1, decided: 42, chunks: marked}, {disk: 2, decided: 42, lost: true, chunks: says(v41(8))}, {disk: 3, decided: 41, chunks: says(v41(7))}}, v41(7), nil},
		{"an up disk holds a later version, not kept, that rests on it", []peerReply{{disk: 1, decided: 42, chunks: marked}, {disk: 2, decided: 42, chunks: says(MakeVersion(42, 1))}, {disk: 3, decided: 41, chunks: says(v41(7))}}, v41(8), nil},
	} {
		if _, got := keep(keepEntry(map[uint32][]uint32{42: tc.down}), tc.replies, nil, nil, replicaPlants{}); len(got) != 1 || got[0].kept != tc.kept {
			t.Errorf("%s: decided %+v, want %#x", tc.name, got, tc.kept)
		}
	}
}

// 41.8 was kept from a copy, now gone, by the decisions of 42 and 43, and the PG is in 44. Disk 3 proves that no client heard OK for it. It goes only where a disk that
// lost nothing proves of each interval since 41 that it never activated, else a client may have read it. Each other row drops it with the rule it leans on planted off.
func TestAVersionGoesOnceNoIntervalSinceItsOwnActivated(t *testing.T) {
	t.Parallel()
	ch := core.ChunkID{Volume: 1, Inode: 2}
	says := []ChunkPeer{{Chunk: ch, Whole: v41(7), Logged: v41(7)}}
	lists := []ChunkPeer{{Chunk: ch, Whole: v41(7), Logged: v41(7), Listed: true, Kept: v41(8)}}
	for _, tc := range []struct {
		name    string
		down    map[uint32][]uint32
		replies []peerReply
		kept    uint64
		plant   replicaPlants
	}{
		{"one disk was up in both and has neither decision", nil, []peerReply{{disk: 2, decided: 43, chunks: lists}, {disk: 3, decided: 41, chunks: says}}, v41(7), replicaPlants{}},
		{"a disk for each", map[uint32][]uint32{42: {3}, 43: {1}}, []peerReply{{disk: 1, decided: 41, chunks: says}, {disk: 2, decided: 43, chunks: lists}, {disk: 3, decided: 41, chunks: says}}, v41(7), replicaPlants{}},
		{"none for 42", map[uint32][]uint32{42: {3}}, []peerReply{{disk: 2, decided: 43, chunks: lists}, {disk: 3, decided: 41, chunks: says}}, v41(8), replicaPlants{unservedPlants: unservedPlants{oneProvesIdle: true}}},
		{"none for 43", map[uint32][]uint32{43: {3}}, []peerReply{{disk: 2, decided: 43, chunks: lists}, {disk: 3, decided: 41, chunks: says}}, v41(8), replicaPlants{unservedPlants: unservedPlants{anyProvesIdle: true}}},
		{"the disk that proves it persisted 42", nil, []peerReply{{disk: 2, decided: 43, chunks: lists}, {disk: 3, decided: 42, chunks: says}}, v41(8), replicaPlants{unservedPlants: unservedPlants{oneProvesIdle: true}}},
		{"the disk that proves it lost a record", nil, []peerReply{{disk: 2, decided: 43, chunks: lists}, {disk: 3, decided: 41, lost: true, chunks: says}}, v41(8), replicaPlants{lostCounts: true}},
	} {
		for _, planted := range []bool{false, true} {
			e := keepEntry(tc.down)
			e.Past = append(e.Past, PastInterval{Interval: 43, Members: e.Members})
			e.Interval, e.Members = 44, []Member{{Disk: 1}, {Disk: 2}, {Disk: 3}}
			want, plant := tc.kept, replicaPlants{}
			if planted {
				want, plant = v41(7), tc.plant
			}
			if _, got := keep(e, tc.replies, nil, nil, plant); len(got) != 1 || got[0].kept != want {
				t.Errorf("%s, planted %v: decided %+v, want %#x", tc.name, planted, got, want)
			}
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
